package cmd

import (
	"reflect"
	"testing"
)

func TestLastLinesReturnsExactTail(t *testing.T) {
	got := lastLines("old-1\nold-2\nnew-1\nnew-2\n", 2)
	want := []string{"new-1", "new-2"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("lastLines() = %#v, want %#v", got, want)
	}
}
