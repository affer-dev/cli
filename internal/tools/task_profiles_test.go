package tools

import (
	"sync"
	"testing"
)

func TestSetTaskProfilesConcurrentAndSafe(t *testing.T) {
	r := NewRegistry()

	// Concurrent SetTaskProfiles + Defs reads must not race on r.defs or Params maps.
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 50; i++ {
			r.SetTaskProfiles(map[string]string{
				"reviewer": "Reviews diffs carefully",
				"explorer": "Searches code quickly",
			})
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 50; i++ {
			for _, d := range r.Defs() {
				if d.Name == "task" {
					if props, ok := d.Params["properties"].(map[string]any); ok {
						_ = props["agent"]
					}
				}
			}
		}
	}()
	wg.Wait()

	// Missing "task" definition or non-map Params must not panic.
	empty := &Registry{defs: map[string]Def{}, impl: map[string]func(*Context, map[string]any) Result{}}
	empty.SetTaskProfiles(map[string]string{"a": "desc"})

	malformed := &Registry{
		defs: map[string]Def{"task": {Name: "task", Params: map[string]any{"properties": "not-a-map"}}},
		impl: map[string]func(*Context, map[string]any) Result{},
	}
	malformed.SetTaskProfiles(map[string]string{"a": "desc"})
}
