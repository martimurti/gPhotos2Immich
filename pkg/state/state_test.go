package state

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestSaveRetriesAfterWriteFailure(t *testing.T) {
	filename := filepath.Join(t.TempDir(), "sync-state.json")
	state := New(filename)
	state.Set("gp_photo", "asset-1")
	if err := os.Mkdir(filename+".tmp", 0755); err != nil {
		t.Fatal(err)
	}
	if err := state.Save(); err == nil {
		t.Fatal("expected write failure")
	}
	if err := os.Remove(filename + ".tmp"); err != nil {
		t.Fatal(err)
	}
	if err := state.Save(); err != nil {
		t.Fatal(err)
	}

	saved := New(filename)
	if err := saved.Load(); err != nil {
		t.Fatal(err)
	}
	if id, ok := saved.Get("gp_photo"); !ok || id != "asset-1" {
		t.Fatalf("retried save = %q, %t", id, ok)
	}
}

func TestConcurrentSavesIncludeAllEntries(t *testing.T) {
	filename := filepath.Join(t.TempDir(), "sync-state.json")
	state := New(filename)
	var wg sync.WaitGroup
	for i := range 12 {
		wg.Go(func() {
			state.Set(fmt.Sprint(i), "asset")
			if err := state.Save(); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()

	saved := New(filename)
	if err := saved.Load(); err != nil {
		t.Fatal(err)
	}
	if saved.Count() != 12 {
		t.Fatalf("saved %d entries, want 12", saved.Count())
	}
}
