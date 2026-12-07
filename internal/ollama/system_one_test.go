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
