package agentsession

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"
)

// Event is the part of an agent hook or notification that identifies a
// session. Message text and other conversation content are dropped.
type Event struct {
	Time       time.Time `json:"time"`
	Event      string    `json:"event,omitempty"`
	Source     string    `json:"source,omitempty"`
	SessionID  string    `json:"session_id"`
	TurnID     string    `json:"turn_id,omitempty"`
	Transcript string    `json:"transcript_path,omitempty"`
	Cwd        string    `json:"cwd,omitempty"`
}

const maxEventInput = 1 << 20

// RecordEvent extracts the identifying fields from a hook or notifier payload
// and appends them to the binding file as one line.
func RecordEvent(path string, payload []byte) error {
	if len(payload) > maxEventInput {
		return errors.New("session event is too large")
	}
	var raw struct {
		HookEvent  string `json:"hook_event_name"`
		Type       string `json:"type"`
		Source     string `json:"source"`
		SessionID  string `json:"session_id"`
		ThreadID   string `json:"thread-id"`
		TurnID     string `json:"turn-id"`
		Transcript string `json:"transcript_path"`
		Cwd        string `json:"cwd"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(payload), &raw); err != nil {
		return fmt.Errorf("read session event: %w", err)
	}
	event := Event{Time: time.Now().UTC(), Event: raw.HookEvent, Source: raw.Source,
		SessionID: raw.SessionID, TurnID: raw.TurnID, Transcript: raw.Transcript, Cwd: raw.Cwd}
	if event.Event == "" {
		event.Event = raw.Type
	}
	if event.SessionID == "" {
		event.SessionID = raw.ThreadID
	}
	if event.SessionID == "" {
		return errors.New("session event has no session ID")
	}
	return appendEvent(path, event)
}

func appendEvent(path string, event Event) error {
	line, err := json.Marshal(event)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		return err
	}
	// One write per line keeps concurrent hooks from interleaving.
	if _, err := f.Write(append(line, '\n')); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// ReadEvents returns the events recorded for a launch.
func ReadEvents(path string) ([]Event, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var events []Event
	dec := json.NewDecoder(f)
	for {
		var event Event
		err := dec.Decode(&event)
		if errors.Is(err, io.EOF) {
			return events, nil
		}
		if err != nil {
			return events, fmt.Errorf("read %s: %w", path, err)
		}
		if event.SessionID != "" {
			events = append(events, event)
		}
	}
}
