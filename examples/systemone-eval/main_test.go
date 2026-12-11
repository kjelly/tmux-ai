package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const rejectedLabel = "REJECTED: System One returned HTTP 201"

// provider answers every question with choice after delay and counts
// requests. It serves only the runner's endpoint, below an optional base path.
func provider(t *testing.T, status int, choice string, delay time.Duration) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != http.MethodPost || (r.URL.Path != "/v1/systemone" && r.URL.Path != "/base/v1/systemone") || r.URL.RawQuery != "" {
			t.Errorf("request %s %s, want POST /v1/systemone", r.Method, r.URL.RequestURI())
			http.NotFound(w, r)
			return
		}
		var request struct{ Questions map[string]any }
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
		}
		time.Sleep(delay)
		answers := map[string]any{}
		for key := range request.Questions {
			answers[key] = map[string]any{"type": "choice", "choice": choice, "confidence": 0.9}
		}
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(map[string]any{"answers": answers})
	}))
	t.Cleanup(server.Close)
	return server, &requests
}

func caseFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "cases.json")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func suiteFile(expected string) string {
	return `{"suites":{"s":{"questions":{"advice":{"type":"choice","instructions":"x","criteria":{"a":"A","` + rejectedLabel + `":"B"}}},
		"cases":[{"id":"c","expected":` + expected + `,"state":{"x":1}}]}}}`
}

func TestRunScoresOnlyRepliesTheRunnerAccepts(t *testing.T) {
	paneFile := `{"questions":{"status":{"type":"choice","instructions":"x","criteria":{"a":"A"}}},"cases":[{"id":"c","expected":"a","state":{"x":1}}]}`
	for name, test := range map[string]struct {
		file, choice string
		status       int
		delay        time.Duration
		args         []string
		want         string
	}{
		"accepted reply":                {suiteFile(`{"advice":"a"}`), "a", 200, 0, nil, "total: 1/1 correct"},
		"wrong choice":                  {suiteFile(`{"advice":"a"}`), rejectedLabel, 200, 0, nil, "total: 0/1 correct"},
		"single label":                  {suiteFile(`"a"`), "a", 200, 0, nil, "total: 1/1 correct"},
		"unscored question is asked":    {`{"suites":{"s":{"questions":{"advice":{"type":"choice","criteria":{"a":"A"}},"source":{"type":"choice","criteria":{"a":"A"}}},"cases":[{"id":"c","expected":{"advice":"a"},"state":{}}]}}}`, "a", 200, 0, nil, "total: 1/1 correct"},
		"rejected status":               {suiteFile(`{"advice":"a"}`), "a", 201, 0, nil, "total: 0/1 correct"},
		"label equal to the rejection":  {suiteFile(`{"advice":"` + rejectedLabel + `"}`), rejectedLabel, 201, 0, nil, "total: 0/1 correct"},
		"reply within the advice limit": {suiteFile(`{"advice":"a"}`), "a", 200, 300 * time.Millisecond, []string{"--lookup", "9s"}, "total: 1/1 correct"},
		"reply after the advice limit":  {suiteFile(`{"advice":"a"}`), "a", 200, 300 * time.Millisecond, []string{"--lookup", "9900ms"}, "total: 0/1 correct"},
		"pane limit ignores lookup":     {paneFile, "a", 200, 300 * time.Millisecond, []string{"--lookup", "9900ms"}, "total: 1/1 correct"},
		"reply after --timeout":         {paneFile, "a", 200, 300 * time.Millisecond, []string{"--timeout", "100ms"}, "total: 0/1 correct"},
	} {
		t.Run(name, func(t *testing.T) {
			server, _ := provider(t, test.status, test.choice, test.delay)
			var out, errOut bytes.Buffer
			args := append([]string{"--model", "m", "--host", server.URL}, test.args...)
			if status := run(append(args, caseFile(t, test.file)), "", &out, &errOut); status != 0 {
				t.Fatalf("exit status %d: %s", status, errOut.String())
			}
			if !strings.Contains(out.String(), test.want) {
				t.Errorf("output lacks %q:\n%s", test.want, out.String())
			}
		})
	}
}

func TestRunRejectsUnusableCaseFilesBeforeAnyRequest(t *testing.T) {
	question := `{"advice":{"type":"choice","instructions":"x","criteria":{"a":"A"}}}`
	one := func(c string) string { return `{"suites":{"s":{"questions":` + question + `,"cases":[` + c + `]}}}` }
	for name, file := range map[string]string{
		"not JSON":                  `{`,
		"array":                     `[]`,
		"null":                      `null`,
		"empty suites":              `{"suites":{}}`,
		"null suite":                `{"suites":{"custom":null}}`,
		"suite without cases":       `{"suites":{"s":{"questions":` + question + `}}}`,
		"null case":                 one(`null`),
		"missing id":                one(`{"expected":{"advice":"a"},"state":{}}`),
		"duplicate id":              one(`{"id":"c","expected":{"advice":"a"},"state":{}},{"id":"c","expected":{"advice":"a"},"state":{}}`),
		"missing state":             one(`{"id":"c","expected":{"advice":"a"}}`),
		"null state":                one(`{"id":"c","expected":{"advice":"a"},"state":null}`),
		"no questions":              `{"suites":{"s":{"cases":[{"id":"c","expected":{"advice":"a"},"state":{}}]}}}`,
		"missing expected":          one(`{"id":"c","state":{}}`),
		"empty expected":            one(`{"id":"c","expected":{},"state":{}}`),
		"unasked question":          one(`{"id":"c","expected":{"ghost":"a"},"state":{}}`),
		"unasked with empty label":  one(`{"id":"c","expected":{"ghost":""},"state":{}}`),
		"label outside the choices": one(`{"id":"c","expected":{"advice":"zzz"},"state":{}}`),
		"empty label":               one(`{"id":"c","expected":{"advice":""},"state":{}}`),
		"non-string label":          one(`{"id":"c","expected":{"advice":1},"state":{}}`),
		"label for many questions":  `{"suites":{"s":{"questions":{"a":{"type":"choice","criteria":{"a":"A"}},"b":{"type":"choice","criteria":{"a":"A"}}},"cases":[{"id":"c","expected":"a","state":{}}]}}}`,
		"unscored without choices":  `{"suites":{"s":{"questions":{"advice":{"type":"choice","criteria":{"a":"A"}},"source":{"type":"choice","criteria":{}}},"cases":[{"id":"c","expected":{"advice":"a"},"state":{}}]}}}`,
		"unscored without criteria": `{"suites":{"s":{"questions":{"advice":{"type":"choice","criteria":{"a":"A"}},"source":{"type":"choice"}},"cases":[{"id":"c","expected":{"advice":"a"},"state":{}}]}}}`,
		"null question":             `{"suites":{"s":{"questions":{"advice":{"type":"choice","criteria":{"a":"A"}},"source":null},"cases":[{"id":"c","expected":{"advice":"a"},"state":{}}]}}}`,
		"case question no choices":  `{"suites":{"s":{"questions":` + question + `,"cases":[{"id":"c","expected":{"advice":"a"},"state":{},"questions":{"advice":{"type":"choice","criteria":{"a":"A"}},"source":{"type":"choice","criteria":{}}}}]}}}`,
		"empty case questions":      `{"suites":{"s":{"questions":` + question + `,"cases":[{"id":"c","expected":{"advice":"a"},"state":{},"questions":{}}]}}}`,
		"question of another type":  `{"suites":{"s":{"questions":{"advice":{"type":"number","criteria":{"a":"A"}}},"cases":[{"id":"c","expected":{"advice":"a"},"state":{}}]}}}`,
		"question without a type":   `{"suites":{"s":{"questions":{"advice":{"criteria":{"a":"A"}}},"cases":[{"id":"c","expected":{"advice":"a"},"state":{}}]}}}`,
		"choice with an empty name": `{"suites":{"s":{"questions":{"advice":{"type":"choice","criteria":{"a":"A","":"B"}}},"cases":[{"id":"c","expected":{"advice":"a"},"state":{}}]}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			server, requests := provider(t, 200, "a", 0)
			var out, errOut bytes.Buffer
			status := run([]string{"--model", "m", "--host", server.URL, caseFile(t, file)}, "", &out, &errOut)
			if status != 1 || errOut.Len() == 0 || requests.Load() != 0 {
				t.Errorf("exit status %d, %d requests, stderr %q, stdout %q", status, requests.Load(), errOut.String(), out.String())
			}
		})
	}
}

func TestRunRejectsUsageErrors(t *testing.T) {
	for _, args := range [][]string{{}, {"--model", "m", "--repeat", "0"}, {"--model", "m", "--lookup", "10s"}, {"--model", "m", "--timeout", "-1s"}, {"--nope"}} {
		var out, errOut bytes.Buffer
		if status := run(args, "", &out, &errOut); status != 2 {
			t.Errorf("run(%q) exit status %d, want 2", args, status)
		}
	}
}

func TestRunKeepsHostSecretsOutOfItsOutput(t *testing.T) {
	server, requests := provider(t, 200, "a", 0)
	address := strings.TrimPrefix(server.URL, "http://")
	secretHost := "http://dummyuser:dummypass@" + address + "/"
	_, port, _ := strings.Cut(address, ":")
	file := caseFile(t, suiteFile(`{"advice":"a"}`))
	for name, test := range map[string]struct {
		args    []string
		envHost string
		status  int
	}{
		"host from the environment":   {[]string{"--model", "m", file}, secretHost, 0},
		"host from the flag":          {[]string{"--model", "m", "--host", secretHost, file}, "", 0},
		"rejected reply":              {[]string{"--model", "m", "--timeout", "1ns", file}, secretHost, 0},
		"usage error":                 {[]string{"--repeat", "0"}, secretHost, 2},
		"help":                        {[]string{"-h"}, secretHost, 2},
		"unusable case file":          {[]string{"--model", "m", caseFile(t, `{`)}, secretHost, 1},
		"host with a base path":       {[]string{"--model", "m", "--host", "http://dummyuser:dummypass@" + address + "/base/", file}, "", 0},
		"unparsable host":             {[]string{"--model", "m", "--host", "http://dummyuser:dummypass@%zz", file}, "", 2},
		"host without a scheme":       {[]string{"--model", "m", "--host", "dummyuser:dummypass@" + address, file}, "", 2},
		"host with another scheme":    {[]string{"--model", "m", "--host", "ftp://dummyuser:dummypass@" + address, file}, "", 2},
		"host without a name":         {[]string{"--model", "m", "--host", "http://", file}, "", 2},
		"host with only a port":       {[]string{"--model", "m", "--host", "http://:" + port, file}, "", 2},
		"userinfo with only a port":   {[]string{"--model", "m", "--host", "http://dummyuser:dummypass@:" + port, file}, "", 2},
		"host with a query":           {[]string{"--model", "m", "--host", secretHost + "?token=dummytoken", file}, "", 2},
		"host with an empty query":    {[]string{"--model", "m", "--host", secretHost + "?", file}, "", 2},
		"host with a fragment":        {[]string{"--model", "m", file}, secretHost + "#dummyfragment", 2},
		"host with an empty fragment": {[]string{"--model", "m", file}, secretHost + "#", 2},
	} {
		t.Run(name, func(t *testing.T) {
			var out, errOut bytes.Buffer
			before := requests.Load()
			status := run(test.args, test.envHost, &out, &errOut)
			if status != test.status {
				t.Errorf("exit status %d, want %d", status, test.status)
			}
			if sent := requests.Load() - before; status != 0 && sent != 0 {
				t.Errorf("%d requests sent before exit status %d", sent, status)
			}
			if status == 0 && !strings.Contains(out.String(), "total: ") {
				t.Errorf("no score in the output:\n%s", out.String())
			}
			if name != "rejected reply" && status == 0 && !strings.Contains(out.String(), "total: 1/1 correct") {
				t.Errorf("the reply did not score:\n%s", out.String())
			}
			for _, secret := range []string{"dummyuser", "dummypass", "dummytoken", "dummyfragment"} {
				if strings.Contains(out.String()+errOut.String(), secret) {
					t.Errorf("output contains %q:\n%s%s", secret, out.String(), errOut.String())
				}
			}
		})
	}
	if requests.Load() == 0 {
		t.Error("no request reached the provider")
	}
	var out, errOut bytes.Buffer
	run([]string{"--model", "m", file}, secretHost, &out, &errOut)
	if want := "model m at http://" + address + "\n"; !strings.HasPrefix(out.String(), want) {
		t.Errorf("output starts with %q, want %q", strings.SplitN(out.String(), "\n", 2)[0], want)
	}
}

func TestRepositoryCaseFilesAreUsable(t *testing.T) {
	for _, name := range []string{"systemone-pane-status-cases.json", "systemone-loop-advice-cases.json"} {
		suites, err := loadSuites(filepath.Join("..", name))
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range suites {
			if err := s.validate(); err != nil {
				t.Errorf("%s: %v", name, err)
			}
		}
	}
}
