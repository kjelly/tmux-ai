package ollama

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

type systemOneTestTransport func(*http.Request) (*http.Response, error)

func (f systemOneTestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestSystemOneChoose(t *testing.T) {
	for _, tc := range []struct {
		name, response, wantError string
		status                    int
	}{
		{"valid", `{"answers":{"status":{"type":"choice","choice":"working","confidence":0.8}}}`, "", 200},
		{"unknown choice", `{"answers":{"status":{"type":"choice","choice":"terminal text","confidence":0.8}}}`, "invalid System One status choice", 200},
		{"missing confidence", `{"answers":{"status":{"type":"choice","choice":"working"}}}`, "invalid System One status choice", 200},
		{"HTTP error hides pane data", `{"error":"private terminal data"}`, "System One returned HTTP 400", 400},
		{"oversize", strings.Repeat("x", 16<<10) + "x", "invalid System One response size", 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := NewSystemOneClient("http://ollama.invalid:11434/", "tev1:4b")
			client.http.Transport = systemOneTestTransport(func(req *http.Request) (*http.Response, error) {
				if req.Method != http.MethodPost || req.URL.String() != "http://ollama.invalid:11434/v1/systemone" ||
					req.Header.Get("Content-Type") != "application/json" {
					t.Fatalf("unexpected request: %s %s %v", req.Method, req.URL, req.Header)
				}
				var sent struct {
					Model     string
					State     struct{ Agent string }
					Questions map[string]struct {
						Type, Instructions string
						Criteria           map[string]string
					}
				}
				if err := json.NewDecoder(req.Body).Decode(&sent); err != nil {
					t.Fatal(err)
				}
				q := sent.Questions["status"]
				if sent.Model != "tev1:4b" || sent.State.Agent != "agy" || q.Type != "choice" ||
					q.Instructions != "Classify the pane." || q.Criteria["working"] != "An active command" {
					t.Fatalf("unexpected payload: %+v", sent)
				}
				return &http.Response{StatusCode: tc.status, Header: make(http.Header),
					Body: io.NopCloser(strings.NewReader(tc.response))}, nil
			})
			answer, err := client.Choose(context.Background(), map[string]string{"agent": "agy"}, ChoiceQuestion{
				Instructions: "Classify the pane.", Criteria: map[string]string{"working": "An active command"},
			})
			if tc.wantError != "" {
				if err == nil || err.Error() != tc.wantError {
					t.Fatalf("error = %v, want %q", err, tc.wantError)
				}
				return
			}
			if err != nil || answer.Choice != "working" || answer.Confidence == nil || *answer.Confidence != 0.8 {
				t.Fatalf("answer = %+v, err = %v", answer, err)
			}
		})
	}
}

func TestSystemOneChooseManyValidatesEachAnswer(t *testing.T) {
	const first = `"first":{"type":"choice","choice":"fix","confidence":0.9}`
	const second = `"second":{"type":"choice","choice":"wait","confidence":0.7}`
	client := NewSystemOneClient("http://ollama.invalid", "tev1:4b")
	questions := map[string]ChoiceQuestion{
		"first":  {Criteria: map[string]string{"fix": "Start fixing"}},
		"second": {Criteria: map[string]string{"wait": "Wait"}},
	}
	for _, tc := range []struct{ name, answers, wantError string }{
		{"both choices", first + "," + second, ""},
		{"missing second choice", first, "invalid System One second choice"},
		{"wrong choice under second key", first + "," + strings.Replace(second, "wait", "fix", 1), "invalid System One second choice"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client.http.Transport = systemOneTestTransport(func(req *http.Request) (*http.Response, error) {
				var payload struct {
					Questions map[string]struct{ Type string }
				}
				if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
					t.Fatal(err)
				}
				if len(payload.Questions) != 2 || payload.Questions["first"].Type != "choice" || payload.Questions["second"].Type != "choice" {
					t.Fatalf("unexpected questions: %+v", payload.Questions)
				}
				return &http.Response{StatusCode: http.StatusOK,
					Body: io.NopCloser(strings.NewReader(`{"answers":{` + tc.answers + `}}`))}, nil
			})
			answers, err := client.ChooseMany(context.Background(), nil, questions)
			if tc.wantError != "" {
				if err == nil || err.Error() != tc.wantError || answers != nil {
					t.Fatalf("answers = %+v, error = %v, want %q", answers, err, tc.wantError)
				}
			} else if err != nil || answers["first"].Choice != "fix" || answers["second"].Choice != "wait" {
				t.Fatalf("answers = %+v, error = %v", answers, err)
			}
		})
	}
}
