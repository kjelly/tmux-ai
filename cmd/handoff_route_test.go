package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/llmore/tmux-ai/internal/artifact"
)

func collectTestArtifact(t *testing.T, store artifact.Store, member string, round int, name string) []artifact.Ref {
	t.Helper()
	outbox, err := store.NewOutbox(member, round)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outbox, name), []byte("content"), 0o600); err != nil {
		t.Fatal(err)
	}
	refs, err := store.Collect(member, round, outbox, nil)
	if err != nil {
		t.Fatal(err)
	}
	return refs
}

func TestRoutePayloadPrefersProducedArtifacts(t *testing.T) {
	store, err := artifact.New(t.TempDir(), true, artifact.DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	produced := collectTestArtifact(t, store, "reviewer", 1, "review.md")
	incoming := collectTestArtifact(t, store, "fixer", 2, "fix.md")
	engine := handoffEngine{Transport: resolvedHandoffConfig{Transport: handoffTransportFile}}
	result := turnResult{Produced: produced, Incoming: incoming}
	relay, err := engine.routePayload(result, handoffRoute{}, store)
	if err != nil {
		t.Fatal(err)
	}
	if len(relay.Artifacts) != 1 || relay.Artifacts[0].ID != produced[0].ID {
		t.Fatalf("relay artifacts = %#v", relay.Artifacts)
	}
}

func TestRoutePayloadForwardsIncomingArtifactsWhenNothingWasProduced(t *testing.T) {
	store, err := artifact.New(t.TempDir(), true, artifact.DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	incoming := collectTestArtifact(t, store, "fixer", 1, "fix.md")
	engine := handoffEngine{Transport: resolvedHandoffConfig{Transport: handoffTransportFile}}
	relay, err := engine.routePayload(turnResult{Incoming: incoming}, handoffRoute{}, store)
	if err != nil {
		t.Fatal(err)
	}
	if len(relay.Artifacts) != 1 || relay.Artifacts[0].ID != incoming[0].ID {
		t.Fatalf("relay artifacts = %#v", relay.Artifacts)
	}
}

func TestRoutePayloadUsesSelectedArtifactIDs(t *testing.T) {
	store, err := artifact.New(t.TempDir(), true, artifact.DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	produced := collectTestArtifact(t, store, "reviewer", 1, "review.md")
	incoming := collectTestArtifact(t, store, "fixer", 2, "fix.md")
	engine := handoffEngine{Transport: resolvedHandoffConfig{Transport: handoffTransportFile}}
	result := turnResult{Produced: produced, Incoming: incoming}
	selected := []string{incoming[0].ID}
	relay, err := engine.routePayload(result, handoffRoute{ArtifactIDs: &selected}, store)
	if err != nil {
		t.Fatal(err)
	}
	if len(relay.Artifacts) != 1 || relay.Artifacts[0].ID != incoming[0].ID {
		t.Fatalf("relay artifacts = %#v", relay.Artifacts)
	}
	unknown := []string{"a-r9999-01-deadbeef"}
	if _, err := engine.routePayload(result, handoffRoute{ArtifactIDs: &unknown}, store); err == nil || !strings.Contains(err.Error(), "invalid coordinator artifact id") {
		t.Fatalf("unknown artifact id error = %v", err)
	}
	duplicate := []string{produced[0].ID, produced[0].ID}
	if _, err := engine.routePayload(result, handoffRoute{ArtifactIDs: &duplicate}, store); err == nil || !strings.Contains(err.Error(), "invalid coordinator artifact id") {
		t.Fatalf("duplicate artifact id error = %v", err)
	}
}

func TestRoutePayloadTextTransportRejectsArtifactIDs(t *testing.T) {
	engine := handoffEngine{Transport: resolvedHandoffConfig{Transport: handoffTransportText}}
	result := turnResult{Payload: handoffPayload{Transport: handoffTransportText, Text: "plain text"}}
	relay, err := engine.routePayload(result, handoffRoute{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if relay.Inline != "plain text" || len(relay.Artifacts) != 0 {
		t.Fatalf("relay = %#v", relay)
	}
	selected := []string{"a-r0001-01-deadbeef"}
	if _, err := engine.routePayload(result, handoffRoute{ArtifactIDs: &selected}, nil); err == nil || !strings.Contains(err.Error(), "must omit artifact_ids") {
		t.Fatalf("text transport artifact id error = %v", err)
	}
}
