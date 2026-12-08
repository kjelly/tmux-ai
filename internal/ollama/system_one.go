package ollama

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// SystemOneClient calls Ollama's typed decision endpoint.
type SystemOneClient struct {
	url, model string
	http       *http.Client
}

type ChoiceQuestion struct {
	Instructions string            `json:"instructions"`
	Criteria     map[string]string `json:"criteria"`
}

type ChoiceAnswer struct {
	Choice     string   `json:"choice"`
	Confidence *float64 `json:"confidence"`
}

func NewSystemOneClient(host, model string) *SystemOneClient {
	return &SystemOneClient{
		url: strings.TrimRight(host, "/") + "/v1/systemone", model: model,
		http: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
	}
}

func (c *SystemOneClient) Choose(ctx context.Context, state any, question ChoiceQuestion) (ChoiceAnswer, error) {
	answers, err := c.ChooseMany(ctx, state, map[string]ChoiceQuestion{"status": question})
	return answers["status"], err
}

func (c *SystemOneClient) ChooseMany(ctx context.Context, state any, questions map[string]ChoiceQuestion) (map[string]ChoiceAnswer, error) {
	requestQuestions := make(map[string]any, len(questions))
	for key, question := range questions {
		requestQuestions[key] = map[string]any{
			"type": "choice", "instructions": question.Instructions, "criteria": question.Criteria,
		}
	}
	body, err := json.Marshal(map[string]any{
		"model": c.model, "state": state, "questions": requestQuestions,
	})
	if err != nil {
		return nil, fmt.Errorf("encode System One request")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("invalid System One endpoint")
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("System One request failed")
	}
	defer resp.Body.Close()
	// A provider error can echo pane content. Only report the HTTP status.
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("System One returned HTTP %d", resp.StatusCode)
	}
	const maxResponseBytes = 16 << 10
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil || len(data) > maxResponseBytes {
		return nil, fmt.Errorf("invalid System One response size")
	}
	var result struct {
		Answers map[string]struct {
			Type string `json:"type"`
			ChoiceAnswer
		} `json:"answers"`
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return nil, fmt.Errorf("invalid System One response")
	}
	answers := make(map[string]ChoiceAnswer, len(questions))
	for key, question := range questions {
		answer := result.Answers[key]
		_, allowed := question.Criteria[answer.Choice]
		if answer.Type != "choice" || !allowed || answer.Confidence == nil || *answer.Confidence < 0 || *answer.Confidence > 1 {
			return nil, fmt.Errorf("invalid System One %s choice", key)
		}
		answers[key] = answer.ChoiceAnswer
	}
	return answers, nil
}
