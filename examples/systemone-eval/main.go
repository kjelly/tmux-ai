// Command systemone-eval scores an Ollama decision model against the System
// One case files.
//
// Each case's state and questions go through the client the pr-loop and
// issue-loop runners use, so a reply that client rejects (any status other
// than 200, a truncated or oversized body, a wrongly typed answer, a choice
// outside the criteria, or a confidence outside [0,1]) scores as wrong.
// Expected labels and reasons stay local.
//
// A reply slower than the limit also scores as wrong. For pane status the
// limit is the runner's 30s, which covers the request alone. For loop advice
// the runner's 10s also covers collecting the evidence from GitHub and git
// before the request. The case files replace that step, so --lookup is taken
// off the 10s. Its default of 3s is an assumption of this benchmark, not a
// runner limit: some lookups are capped at 2s or 3s, while others, such as
// the PR view and diff for review triage, may use whatever is left of the
// 10s. The runner times a reply out when the reply takes longer than the 10s
// less the actual lookup time. A reply that scores here can therefore still
// time out in the runner when the lookups take longer than --lookup, and one
// that fails here can succeed when they are quicker, so the default score
// depends on the actual lookup time. Set --lookup to what your lookups take.
//
//	go run ./examples/systemone-eval --host http://localhost:11434 --model tev1:4b
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/llmore/tmux-ai/internal/ollama"
)

// The runner's limits: pane status in cmd/pr_pane_watch.go (the request
// alone) and loop advice in cmd/loop_system_one.go (evidence collection and
// the request together).
const (
	paneTimeout   = 30 * time.Second
	adviceTimeout = 10 * time.Second
)

// question is a choice question as the case files write it.
type question struct {
	Type         string            `json:"type"`
	Instructions string            `json:"instructions"`
	Criteria     map[string]string `json:"criteria"`
}

type testCase struct {
	ID        string              `json:"id"`
	Expected  json.RawMessage     `json:"expected"`
	State     json.RawMessage     `json:"state"`
	Questions map[string]question `json:"questions"`
}

type suite struct {
	name      string
	timeout   time.Duration
	shared    bool                // the runner spends part of the limit collecting evidence
	Questions map[string]question `json:"questions"`
	Cases     []testCase          `json:"cases"`
}

type row struct {
	id, key, want, got string
	rejected           bool // the runner would discard the reply; got holds the reason
	confidence         *float64
}

func (r row) correct() bool { return !r.rejected && r.want == r.got }

func loadSuites(path string) ([]suite, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var file struct {
		suite
		Suites map[string]*suite `json:"suites"`
	}
	if err := json.Unmarshal(data, &file); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if file.Suites == nil {
		// The pane status file holds one unnamed suite with a single question.
		file.name, file.timeout = strings.TrimSuffix(filepath.Base(path), ".json"), paneTimeout
		return []suite{file.suite}, nil
	}
	if len(file.Suites) == 0 {
		return nil, fmt.Errorf("%s: suites is empty", path)
	}
	var names []string
	for name := range file.Suites {
		names = append(names, name)
	}
	sort.Strings(names)
	var suites []suite
	for _, name := range names {
		if file.Suites[name] == nil {
			return nil, fmt.Errorf("%s: suite %q must be an object", path, name)
		}
		file.Suites[name].name, file.Suites[name].timeout, file.Suites[name].shared = name, adviceTimeout, true
		suites = append(suites, *file.Suites[name])
	}
	return suites, nil
}

// expected reads either {"question": "label"} or, for one question, "label".
// Every scored question must be asked and its label must be one of that
// question's choices; otherwise a reply could not be compared with it.
func (c testCase) expected(questions map[string]ollama.ChoiceQuestion) (map[string]string, error) {
	want := map[string]string{}
	if json.Unmarshal(c.Expected, &want) != nil {
		var label string
		if err := json.Unmarshal(c.Expected, &label); err != nil || len(questions) != 1 {
			return nil, fmt.Errorf("case %q: expected must be an object of question labels, or one label for a single question", c.ID)
		}
		for key := range questions {
			want[key] = label
		}
	}
	if len(want) == 0 {
		return nil, fmt.Errorf("case %q: expected names no question", c.ID)
	}
	for key, label := range want {
		question, asked := questions[key]
		if !asked {
			return nil, fmt.Errorf("case %q: expected names question %q, which is not asked", c.ID, key)
		}
		if _, allowed := question.Criteria[label]; !allowed {
			return nil, fmt.Errorf("case %q: expected label %q is not a choice of question %q", c.ID, label, key)
		}
	}
	return want, nil
}

// questions returns the case's own questions, or the suite's, in the form
// the runner's client takes.
func (s suite) questions(c testCase) map[string]ollama.ChoiceQuestion {
	source := s.Questions
	if c.Questions != nil {
		source = c.Questions
	}
	questions := make(map[string]ollama.ChoiceQuestion, len(source))
	for key, q := range source {
		questions[key] = ollama.ChoiceQuestion{Instructions: q.Instructions, Criteria: q.Criteria}
	}
	return questions
}

// checkQuestions rejects questions no reply could answer. The runner's client
// sends every question as a choice and discards a reply unless each one,
// scored or not, is answered with one of its choices.
func (s suite) checkQuestions(c testCase) error {
	source := s.Questions
	if c.Questions != nil {
		source = c.Questions
	}
	if len(source) == 0 {
		return fmt.Errorf("questions are required")
	}
	for key, q := range source {
		if q.Type != "choice" {
			return fmt.Errorf("question %q: type must be \"choice\", got %q", key, q.Type)
		}
		if len(q.Criteria) == 0 {
			return fmt.Errorf("question %q has no choices", key)
		}
		if _, empty := q.Criteria[""]; empty {
			return fmt.Errorf("question %q has a choice with an empty name", key)
		}
	}
	return nil
}

// validate checks every case before any request is sent.
func (s suite) validate() error {
	if len(s.Cases) == 0 {
		return fmt.Errorf("suite %q has no cases", s.name)
	}
	ids := map[string]bool{}
	for i, c := range s.Cases {
		if c.ID == "" || ids[c.ID] {
			return fmt.Errorf("suite %q case %d: id %q must be set and unique within the suite", s.name, i, c.ID)
		}
		ids[c.ID] = true
		if len(c.State) == 0 || string(c.State) == "null" {
			return fmt.Errorf("suite %q case %q: state is required", s.name, c.ID)
		}
		if err := s.checkQuestions(c); err != nil {
			return fmt.Errorf("suite %q case %q: %w", s.name, c.ID, err)
		}
		if _, err := c.expected(s.questions(c)); err != nil {
			return fmt.Errorf("suite %q %w", s.name, err)
		}
	}
	return nil
}

// group reports review answers together: they use one numeric key per finding.
func group(key string) string {
	if strings.Trim(key, "0123456789") == "" {
		return "finding"
	}
	return key
}

func evaluate(out io.Writer, s suite, client *ollama.SystemOneClient, repeat int, timeout, lookup time.Duration) (correct, total int, err error) {
	limit := "limit " + timeout.String()
	if timeout <= 0 {
		timeout, limit = s.timeout, "limit "+s.timeout.String()
		if s.shared {
			timeout -= lookup
			limit = fmt.Sprintf("limit %s: the runner's %s less an assumed %s for evidence lookups", timeout, s.timeout, lookup)
		}
	}
	var rows []row
	var latencies []time.Duration
	for _, c := range s.Cases {
		questions := s.questions(c)
		want, err := c.expected(questions)
		if err != nil {
			return 0, 0, err
		}
		keys := make([]string, 0, len(want))
		for key := range want {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for i := 0; i < repeat; i++ {
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			started := time.Now()
			answers, err := client.ChooseMany(ctx, c.State, questions)
			latencies = append(latencies, time.Since(started))
			cancel()
			for _, key := range keys {
				r := row{id: c.ID, key: key, want: want[key]}
				if err != nil {
					// The runner discards the whole reply.
					r.rejected, r.got = true, "REJECTED: "+err.Error()
				} else {
					r.got, r.confidence = answers[key].Choice, answers[key].Confidence
				}
				rows = append(rows, r)
			}
		}
	}
	if len(latencies) == 0 {
		return 0, 0, nil
	}
	sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
	fmt.Fprintf(out, "\n=== %s: %d cases, latency p50 %.2fs max %.2fs (%s)\n", s.name, len(s.Cases),
		latencies[len(latencies)/2].Seconds(), latencies[len(latencies)-1].Seconds(), limit)
	var kinds []string
	byKind := map[string][]row{}
	for _, r := range rows {
		kind := group(r.key)
		if byKind[kind] == nil {
			kinds = append(kinds, kind)
		}
		byKind[kind] = append(byKind[kind], r)
	}
	for _, kind := range kinds {
		selected := byKind[kind]
		right := 0
		var sums, counts [2]float64
		for _, r := range selected {
			outcome := 1
			if r.correct() {
				right, outcome = right+1, 0
			}
			if r.confidence != nil {
				sums[outcome], counts[outcome] = sums[outcome]+*r.confidence, counts[outcome]+1
			}
		}
		total, correct = total+len(selected), correct+right
		fmt.Fprintf(out, "[%s] %d/%d correct (%.0f%%)\n", kind, right, len(selected), 100*float64(right)/float64(len(selected)))
		for outcome, title := range []string{"correct", "wrong"} {
			if counts[outcome] > 0 {
				fmt.Fprintf(out, "  mean confidence when %s: %.2f\n", title, sums[outcome]/counts[outcome])
			}
		}
	}
	// One line per missed question, with each distinct answer seen for it.
	type question struct{ id, key string }
	var misses []row
	got := map[question][]string{}
	for _, r := range rows {
		if r.correct() {
			continue
		}
		miss := question{r.id, r.key}
		if got[miss] == nil {
			misses = append(misses, r)
		}
		if !slices.Contains(got[miss], r.got) {
			got[miss] = append(got[miss], r.got)
		}
	}
	for _, r := range misses {
		fmt.Fprintf(out, "  MISS %s[%s] expected %s, got %s\n", r.id, r.key, r.want, strings.Join(got[question{r.id, r.key}], ", "))
	}
	return correct, total, nil
}

// checkHost accepts the base URLs the runner's client can use. The client
// appends /v1/systemone to the text of the URL, so a query or fragment would
// swallow that path. It returns the host for the output without the parts
// that can hold secrets: userinfo and path. Its error never quotes the URL.
func checkHost(host string) (display string, err error) {
	u, parseErr := url.Parse(host)
	if parseErr != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || strings.ContainsAny(host, "?#") {
		return "", fmt.Errorf("the host from --host or OLLAMA_HOST must be an http or https URL with a host name and no query or fragment")
	}
	return u.Scheme + "://" + u.Host, nil
}

func main() {
	os.Exit(run(os.Args[1:], os.Getenv("OLLAMA_HOST"), os.Stdout, os.Stderr))
}

// run returns the exit status: 0 after scoring, 1 for a case file it cannot
// use, 2 for a usage error.
func run(args []string, envHost string, out, errOut io.Writer) int {
	flags := flag.NewFlagSet("systemone-eval", flag.ContinueOnError)
	flags.SetOutput(errOut)
	// The environment's host is not the flag's default: usage would print it,
	// and it may hold credentials.
	host := flags.String("host", "", "Ollama host (default: OLLAMA_HOST, or http://localhost:11434)")
	model := flags.String("model", "", "Ollama decision model, for example tev1:4b (required)")
	repeat := flags.Int("repeat", 1, "requests per case")
	lookup := flags.Duration("lookup", 3*time.Second, "assumed time the runner spends collecting evidence, taken off its 10s loop advice limit; scores depend on it")
	timeout := flags.Duration("timeout", 0, "limit per request, replacing the default (30s for pane status, 10s less --lookup for loop advice)")
	flags.Usage = func() {
		fmt.Fprintln(errOut, "usage: go run ./examples/systemone-eval --model MODEL [flags] [case files]\n\nWithout case files, run from the repository root to use both files in examples/.")
		flags.PrintDefaults()
	}
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *model == "" || *repeat < 1 || *timeout < 0 || *lookup < 0 || *lookup >= adviceTimeout {
		flags.Usage()
		return 2
	}
	if *host == "" {
		*host = envHost
	}
	if *host == "" {
		*host = "http://localhost:11434"
	}
	shownHost, err := checkHost(*host)
	if err != nil {
		fmt.Fprintln(errOut, err)
		return 2
	}
	files := flags.Args()
	if len(files) == 0 {
		files = []string{"examples/systemone-pane-status-cases.json", "examples/systemone-loop-advice-cases.json"}
	}
	var suites []suite
	for _, path := range files {
		loaded, err := loadSuites(path)
		if err != nil {
			fmt.Fprintln(errOut, err)
			return 1
		}
		for _, s := range loaded {
			if err := s.validate(); err != nil {
				fmt.Fprintf(errOut, "%s: %v\n", path, err)
				return 1
			}
		}
		suites = append(suites, loaded...)
	}
	fmt.Fprintf(out, "model %s at %s\n", *model, shownHost)
	client := ollama.NewSystemOneClient(*host, *model)
	correct, total := 0, 0
	for _, s := range suites {
		right, count, err := evaluate(out, s, client, *repeat, *timeout, *lookup)
		if err != nil {
			fmt.Fprintln(errOut, err)
			return 1
		}
		correct, total = correct+right, total+count
	}
	fmt.Fprintf(out, "\ntotal: %d/%d correct\n", correct, total)
	return 0
}
