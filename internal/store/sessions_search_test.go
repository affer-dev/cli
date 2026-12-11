package store

import (
	"path/filepath"
	"testing"

	"github.com/affer-dev/affer/internal/schema"
)

func TestListSessionsWithFilterQuery(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	projA := filepath.Join(dir, "projA")
	projB := filepath.Join(dir, "projB")

	// Session 1: matches via title (case-insensitive)
	sTitle, err := st.CreateSession(&schema.Session{
		ID:          "sess-title",
		Title:       "Refactor Billing Pipeline",
		ProjectDir:  projA,
		TimeCreated: 100,
		TimeUpdated: 100,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Session 2: matches via parts.data content
	sPart, err := st.CreateSession(&schema.Session{
		ID:          "sess-part",
		Title:       "Routine Maintenance",
		ProjectDir:  projA,
		TimeCreated: 200,
		TimeUpdated: 200,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.AppendMessage(&schema.Message{
		ID: "m-part", SessionID: sPart.ID, Role: schema.RoleUser, TimeCreated: 201,
		Parts: []schema.Part{{ID: "p-part", Type: schema.PartText, Text: "Investigate QuantumFlux panic in worker", Time: 201}},
	}); err != nil {
		t.Fatal(err)
	}

	// Session 3: matches via files.path
	sFile, err := st.CreateSession(&schema.Session{
		ID:          "sess-file",
		Title:       "Minor Cleanup",
		ProjectDir:  projA,
		TimeCreated: 300,
		TimeUpdated: 300,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SnapshotInsert(&schema.Snapshot{
		ID:          "snap-file-1",
		SessionID:   sFile.ID,
		MessageID:   "m-file",
		Path:        "internal/payments/LedgerReconciler.go",
		Content:     "package payments\n",
		Version:     "1",
		TimeCreated: 301,
	}); err != nil {
		t.Fatal(err)
	}

	// Session 4: different project + archived, with overlapping keyword
	sArchived, err := st.CreateSession(&schema.Session{
		ID:          "sess-arch",
		Title:       "Archived Billing Notes",
		ProjectDir:  projA,
		TimeCreated: 400,
		TimeUpdated: 400,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.ArchiveSession(sArchived.ID); err != nil {
		t.Fatal(err)
	}

	sOtherProj, err := st.CreateSession(&schema.Session{
		ID:          "sess-other-proj",
		Title:       "Other Project Billing",
		ProjectDir:  projB,
		TimeCreated: 500,
		TimeUpdated: 500,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Session 5: literal wildcard characters %, _, and \
	sWild, err := st.CreateSession(&schema.Session{
		ID:          "sess-wild",
		Title:       `Discount 50% on foo_bar\baz`,
		ProjectDir:  projA,
		TimeCreated: 600,
		TimeUpdated: 600,
	})
	if err != nil {
		t.Fatal(err)
	}

	t.Run("matches title case-insensitively", func(t *testing.T) {
		got, err := st.ListSessionsWithFilter(ListSessionsFilter{
			ProjectDir: projA,
			Query:      "billing",
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 || got[0].ID != sTitle.ID {
			t.Fatalf("got %d sessions (%v), want only %s", len(got), sessionIDs(got), sTitle.ID)
		}
	})

	t.Run("matches parts.data content case-insensitively", func(t *testing.T) {
		got, err := st.ListSessionsWithFilter(ListSessionsFilter{
			ProjectDir: projA,
			Query:      "quantumflux",
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 || got[0].ID != sPart.ID {
			t.Fatalf("got %d sessions (%v), want only %s", len(got), sessionIDs(got), sPart.ID)
		}
	})

	t.Run("matches files.path case-insensitively", func(t *testing.T) {
		got, err := st.ListSessionsWithFilter(ListSessionsFilter{
			ProjectDir: projA,
			Query:      "ledgerreconciler.go",
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 || got[0].ID != sFile.ID {
			t.Fatalf("got %d sessions (%v), want only %s", len(got), sessionIDs(got), sFile.ID)
		}
	})

	t.Run("composes with ProjectDir and IncludeArchived", func(t *testing.T) {
		// With IncludeArchived=true in projA: sTitle + sArchived (excludes projB)
		got, err := st.ListSessionsWithFilter(ListSessionsFilter{
			ProjectDir:      projA,
			IncludeArchived: true,
			Query:           "billing",
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 2 {
			t.Fatalf("got %d sessions (%v), want 2 (%s, %s)", len(got), sessionIDs(got), sTitle.ID, sArchived.ID)
		}

		// With AllProjects=true and IncludeArchived=false: sTitle + sOtherProj
		gotAll, err := st.ListSessionsWithFilter(ListSessionsFilter{
			AllProjects: true,
			Query:       "billing",
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(gotAll) != 2 {
			t.Fatalf("got %d sessions (%v), want 2 (%s, %s)", len(gotAll), sessionIDs(gotAll), sTitle.ID, sOtherProj.ID)
		}
	})

	t.Run("safely escapes LIKE wildcards %, _, and backslash", func(t *testing.T) {
		for _, q := range []string{"50%", "foo_bar", `bar\baz`} {
			got, err := st.ListSessionsWithFilter(ListSessionsFilter{
				ProjectDir: projA,
				Query:      q,
			})
			if err != nil {
				t.Fatalf("query %q: %v", q, err)
			}
			if len(got) != 1 || got[0].ID != sWild.ID {
				t.Fatalf("query %q: got %v, want only %s", q, sessionIDs(got), sWild.ID)
			}
		}

		// A raw "%" query must NOT match all sessions; only the one containing literal '%'.
		gotPct, err := st.ListSessionsWithFilter(ListSessionsFilter{
			AllProjects:     true,
			IncludeArchived: true,
			Query:           "%",
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(gotPct) != 1 || gotPct[0].ID != sWild.ID {
			t.Fatalf("query %% matched %v, want only %s", sessionIDs(gotPct), sWild.ID)
		}

		// "fooXbar" must not match "foo_bar" via unescaped '_' wildcard.
		gotUnderscore, err := st.ListSessionsWithFilter(ListSessionsFilter{
			AllProjects:     true,
			IncludeArchived: true,
			Query:           "foo_bar",
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(gotUnderscore) != 1 || gotUnderscore[0].ID != sWild.ID {
			t.Fatalf("query foo_bar matched %v, want only %s", sessionIDs(gotUnderscore), sWild.ID)
		}
	})
}

func sessionIDs(list []*schema.Session) []string {
	out := make([]string, len(list))
	for i, s := range list {
		out[i] = s.ID
	}
	return out
}
