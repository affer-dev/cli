package store

import (
	"testing"
	"time"

	"github.com/affer-dev/affer/internal/schema"
)

// LIKE wildcards in a user-typed prefix must not match arbitrary sessions.
func TestResolveSessionPrefixEscapesWildcards(t *testing.T) {
	st, dir := openCodexTestStore(t)
	now := time.Now().UnixMilli()
	if _, err := st.CreateSession(&schema.Session{ID: "abcd1234-only", Title: "t", ProjectDir: dir, TimeCreated: now, TimeUpdated: now}); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"____", "%%%%", "ab%d"} {
		if sess, err := st.ResolveSession(q, dir, true); err == nil && sess != nil {
			t.Errorf("%q resolved to %s; wildcards must be literal", q, sess.ID)
		}
	}
	if sess, err := st.ResolveSession("abcd", dir, true); err != nil || sess.ID != "abcd1234-only" {
		t.Fatalf("real prefix: %v %v", sess, err)
	}
}
