package workspace

import (
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestPublishAndResume(t *testing.T) {
	root := filepath.Join(t.TempDir(), "workspaces")
	store, err := Open(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	var doc View
	save := func(user string, command Command) {
		t.Helper()
		command.Expected = doc.Version
		var err error
		doc, err = store.Save(user, doc.ID, command, time.Now().UTC())
		if err != nil {
			t.Fatal(err)
		}
	}
	save("ALICE", Command{Action: "save", Name: "Pump", Kind: "sql", Content: "SELECT 1"})
	id := doc.ID
	save("ALICE", Command{Action: "share", Grants: map[string]string{"bob": "editor", "Carl": "viewer"}})
	if _, err := store.Read("CARL", id, 0); !errors.Is(err, ErrMissing) {
		t.Fatal("viewer saw private draft", err)
	}
	save("ALICE", Command{Action: "publish", Revision: 1})
	save("BOB", Command{Action: "save", Content: "SELECT 2"})
	store, err = Open(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, user := range []string{"ALICE", "BOB", "CARL", "DORA"} {
		list, err := store.List(user)
		if err != nil {
			t.Fatal(err)
		}
		if user == "DORA" {
			if len(list) != 0 {
				t.Fatal(user, list)
			}
			continue
		}
		if len(list) != 1 {
			t.Fatal(user, list)
		}
		v, err := store.Read(user, id, 0)
		if err != nil {
			t.Fatal(user, err)
		}
		if user == "CARL" {
			if v.Content != "SELECT 1" || v.Version != 3 || len(v.Changes) != 1 || v.Grants != nil {
				t.Fatal("viewer got draft metadata", v)
			}
		} else if v.Content != "SELECT 2" || v.Version != 4 {
			t.Fatal("missing draft", v)
		}
	}
	if _, err := store.Read("CARL", id, 4); !errors.Is(err, ErrMissing) {
		t.Fatal(err)
	}
	if _, err := store.Save("ALICE", id, Command{Action: "save", Expected: 3}, time.Now()); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	for _, actor := range []string{"CARL", "BOB"} {
		for _, action := range []string{"share", "publish", "restore"} {
			if _, err := store.Save(actor, id, Command{Action: action, Expected: 4, Revision: 1}, time.Now()); !errors.Is(err, ErrDenied) {
				t.Fatal(actor, action, err)
			}
		}
		if err := store.Remove(actor, id, 4); !errors.Is(err, ErrDenied) {
			t.Fatal(actor, err)
		}
	}
	save("ALICE", Command{Action: "restore", Revision: 1})
	if doc.Content != "SELECT 1" || doc.Published != 3 {
		t.Fatal(doc)
	}
	for i := 0; i < retained+3; i++ {
		save("BOB", Command{Action: "save", Content: "SELECT 3"})
	}
	if len(doc.Changes) != retained {
		t.Fatal(len(doc.Changes))
	}
	if view, err := store.Read("CARL", id, 0); err != nil || view.Content != "SELECT 1" {
		t.Fatal(view, err)
	}
	save("ALICE", Command{Action: "share"})
	if _, err := store.Read("BOB", id, 0); !errors.Is(err, ErrMissing) {
		t.Fatal(err)
	}
	if err := store.Remove("ALICE", id, doc.Version); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Read("ALICE", id, 0); !errors.Is(err, ErrMissing) {
		t.Fatal(err)
	}
}

func TestPrivateLocation(t *testing.T) {
	root := t.TempDir()
	if _, err := Open(filepath.Join(root, "workspaces"), []string{root}); err == nil {
		t.Fatal("workspace inside public file mount")
	}
}

func TestConcurrentUpdates(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "docs"), nil)
	if err != nil {
		t.Fatal(err)
	}
	doc, err := store.Save("SYS", "", Command{Action: "save", Kind: "tql", Name: "Check"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	results := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func() {
			_, err := store.Save("SYS", doc.ID, Command{Action: "save", Expected: 1, Content: "next"}, time.Now())
			results <- err
		}()
	}
	conflicts := 0
	for i := 0; i < 2; i++ {
		if err := <-results; errors.Is(err, ErrConflict) {
			conflicts++
		} else if err != nil {
			t.Fatal(err)
		}
	}
	if conflicts != 1 {
		t.Fatal("expected one conflict")
	}
}
