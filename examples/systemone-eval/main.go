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
// before the request. The case files replace that step, so --lookup (3s by
// default, the longest single lookup the runner allows) is taken off the 10s.
// Set --lookup to what your lookups take.
//
//	go run ./examples/systemone-eval --host http://localhost:11434 --model tev1:4b
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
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

type testCase struct {
	ID        string                           `json:"id"`
	Expected  json.RawMessage                  `json:"expected"`
	State     json.RawMessage                  `json:"state"`
	Questions map[string]ollama.ChoiceQuestion `json:"questions"`
}

type suite struct {
	name      string
	timeout   time.Duration
	shared    bool                             // the runner spends part of the limit collecting evidence
	Questions map[string]ollama.ChoiceQuestion `json:"questions"`
	Cases     []testCase                       `json:"cases"`
}

type row struct {
	id, key, want, got string
	confidence         *float64
}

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
	var names []string
	for name := range file.Suites {
		names = append(names, name)
	}
	sort.Strings(names)
	var suites []suite
	for _, name := range names {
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

// questions returns the case's own questions, or the suite's.
func (s suite) questions(c testCase) map[string]ollama.ChoiceQuestion {
	if c.Questions != nil {
		return c.Questions
	}
	return s.Questions
}

// validate checks every case before any request is sent.
func (s suite) validate() error {
	if len(s.Cases) == 0 {
		return fmt.Errorf("suite %q has no cases", s.name)
	}
	for _, c := range s.Cases {
		if len(c.State) == 0 || len(s.questions(c)) == 0 {
			return fmt.Errorf("suite %q case %q: state and questions are required", s.name, c.ID)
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

func evaluate(s suite, client *ollama.SystemOneClient, repeat int, timeout, lookup time.Duration) (correct, total int, err error) {
	limit := "limit " + timeout.String()
	if timeout <= 0 {
		timeout, limit = s.timeout, "limit "+s.timeout.String()
		if s.shared {
			timeout -= lookup
			limit = fmt.Sprintf("limit %s: the runner's %s less %s for evidence lookups", timeout, s.timeout, lookup)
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
					r.got = "REJECTED: " + err.Error()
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
	fmt.Printf("\n=== %s: %d cases, latency p50 %.2fs max %.2fs (%s)\n", s.name, len(s.Cases),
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
			if r.want == r.got {
				right, outcome = right+1, 0
			}
			if r.confidence != nil {
				sums[outcome], counts[outcome] = sums[outcome]+*r.confidence, counts[outcome]+1
			}
		}
		total, correct = total+len(selected), correct+right
		fmt.Printf("[%s] %d/%d correct (%.0f%%)\n", kind, right, len(selected), 100*float64(right)/float64(len(selected)))
		for outcome, title := range []string{"correct", "wrong"} {
			if counts[outcome] > 0 {
				fmt.Printf("  mean confidence when %s: %.2f\n", title, sums[outcome]/counts[outcome])
			}
		}
	}
	// One line per missed question, with each distinct answer seen for it.
	var misses []string
	got := map[string][]string{}
	for _, r := range rows {
		if r.want == r.got {
			continue
		}
		miss := fmt.Sprintf("%s[%s] expected %s", r.id, r.key, r.want)
		if got[miss] == nil {
			misses = append(misses, miss)
		}
		if !strings.Contains("\x00"+strings.Join(got[miss], "\x00")+"\x00", "\x00"+r.got+"\x00") {
			got[miss] = append(got[miss], r.got)
		}
	}
	for _, miss := range misses {
		fmt.Printf("  MISS %s, got %s\n", miss, strings.Join(got[miss], ", "))
	}
	return correct, total, nil
}

func main() {
	host := os.Getenv("OLLAMA_HOST")
	if host == "" {
		host = "http://localhost:11434"
	}
	flag.StringVar(&host, "host", host, "Ollama host")
	model := flag.String("model", "", "Ollama decision model, for example tev1:4b (required)")
	repeat := flag.Int("repeat", 1, "requests per case")
	lookup := flag.Duration("lookup", 3*time.Second, "time the runner spends collecting evidence, taken off its 10s loop advice limit")
	timeout := flag.Duration("timeout", 0, "limit per request, replacing the default (30s for pane status, 10s less --lookup for loop advice)")
	flag.Usage = func() {
		fmt.Fprintln(flag.CommandLine.Output(), "usage: go run ./examples/systemone-eval --model MODEL [flags] [case files]\n\nWithout case files, run from the repository root to use both files in examples/.")
		flag.PrintDefaults()
	}
	flag.Parse()
	if *model == "" || *repeat < 1 || *timeout < 0 || *lookup < 0 || *lookup >= adviceTimeout {
		flag.Usage()
		os.Exit(2)
	}
	files := flag.Args()
	if len(files) == 0 {
		files = []string{"examples/systemone-pane-status-cases.json", "examples/systemone-loop-advice-cases.json"}
	}
	fmt.Printf("model %s at %s\n", *model, host)
	client := ollama.NewSystemOneClient(host, *model)
	var suites []suite
	for _, path := range files {
		loaded, err := loadSuites(path)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		for _, s := range loaded {
			if err := s.validate(); err != nil {
				fmt.Fprintf(os.Stderr, "%s: %v\n", path, err)
				os.Exit(1)
			}
		}
		suites = append(suites, loaded...)
	}
	correct, total := 0, 0
	for _, s := range suites {
		right, count, err := evaluate(s, client, *repeat, *timeout, *lookup)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		correct, total = correct+right, total+count
	}
	fmt.Printf("\ntotal: %d/%d correct\n", correct, total)
}
