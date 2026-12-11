package store

import (
	"path/filepath"
	"testing"

	"github.com/affer-dev/affer/internal/schema"
)

func TestListChildSessionsOrderingAndIsolation(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "child.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	for _, id := range []string{"parent-1", "parent-2"} {
		if _, err := st.CreateSession(&schema.Session{
			ID:          id,
			Title:       id,
			ProjectDir:  "/repo",
			TimeCreated: 1000,
			TimeUpdated: 1000,
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Insert children out of chronological order to verify ORDER BY time_created ASC.
	children := []*schema.Session{
		{ID: "child-p1-late", ParentID: "parent-1", Title: "third", Source: "subagent", TimeCreated: 3000, TimeUpdated: 3100},
		{ID: "child-p2-only", ParentID: "parent-2", Title: "other", Source: "subagent", TimeCreated: 1500, TimeUpdated: 1600},
		{ID: "child-p1-early", ParentID: "parent-1", Title: "first", Source: "subagent", TimeCreated: 1000, TimeUpdated: 1200},
		{ID: "child-p1-mid", ParentID: "parent-1", Title: "second", Source: "subagent", TimeCreated: 2000, TimeUpdated: 2200},
	}
	for _, c := range children {
		if _, err := st.CreateSession(c); err != nil {
			t.Fatal(err)
		}
	}

	got1, err := st.ListChildSessions("parent-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(got1) != 3 {
		t.Fatalf("parent-1 children = %d, want 3", len(got1))
	}
	wantIDs := []string{"child-p1-early", "child-p1-mid", "child-p1-late"}
	for i, want := range wantIDs {
		if got1[i].ID != want {
			t.Fatalf("parent-1 child[%d] = %q, want %q", i, got1[i].ID, want)
		}
	}

	got2, err := st.ListChildSessions("parent-2")
	if err != nil {
		t.Fatal(err)
	}
	if len(got2) != 1 || got2[0].ID != "child-p2-only" {
		t.Fatalf("parent-2 children = %+v, want only child-p2-only", got2)
	}

	empty, err := st.ListChildSessions("")
	if err != nil || len(empty) != 0 {
		t.Fatalf("empty parentID = (%+v, %v), want (nil, nil)", empty, err)
	}
}
