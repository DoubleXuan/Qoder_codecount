package tests

import (
	"encoding/json"
	"testing"

	"qoder-codecount/pkg/model"
)

func (f *fixture) toolEvent(stage, kind, session, id string) {
	f.t.Helper()
	input := map[string]string{"file_path": "a.c"}
	if kind == "Bash" {
		input = map[string]string{"command": "python generate.py"}
	}
	event := map[string]any{"tool_name": kind, "tool_input": input, "cwd": f.dir, "session_id": session}
	if id != "" {
		event["tool_use_id"] = id
	}
	data, err := json.Marshal(event)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := f.rawHook(stage, string(data)); err != nil {
		f.t.Fatal(err)
	}
}

func TestAsymmetricToolIDs(t *testing.T) {
	const human, ai = model.CategoryHumanPure, model.CategoryAIPure
	for _, kind := range []string{"Edit", "Bash"} {
		for _, tc := range []struct {
			name, pre, post string
			want            model.AttributionCategory
		}{
			{"missing pre ID", "", "a", ai},
			{"missing post ID", "a", "", ai},
			{"exact", "a", "a", ai},
			{"neither ID", "", "", ai},
			{"different IDs", "a", "b", human},
		} {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				f := newFixture(t)
				const before = "int employee_value;\n"
				f.write("a.c", before)
				f.toolEvent("pre", kind, "team_%", tc.pre)
				f.write("a.c", before+"int generated_value;\n")
				f.toolEvent("post", kind, "team_%", tc.post)
				// Replaying a matching event must not claim a later manual edit.
				f.write("a.c", before+"int generated_value;\nint independent_work;\n")
				f.toolEvent("post", kind, "team_%", tc.post)
				f.commit(human, tc.want, human)
			})
		}
	}
}

func TestAmbiguousToolIDsLeaveExactMatchesIntact(t *testing.T) {
	for _, kind := range []string{"Edit", "Bash"} {
		t.Run(kind, func(t *testing.T) {
			f := newFixture(t)
			f.toolEvent("pre", kind, "s", "a")
			f.toolEvent("pre", kind, "s", "b")
			f.write("a.c", "int generated;\n")
			f.toolEvent("post", kind, "s", "")
			f.expectEditorSources()
			f.toolEvent("post", kind, "s", "a")
			f.commit(model.CategoryAIPure)
		})
	}
}

func TestToolBaselineSessionAndKindIsolation(t *testing.T) {
	f := newFixture(t)
	f.write("a.c", "int employee;\n")
	f.toolEvent("pre", "Bash", "session-1", "x")
	f.toolEvent("pre", "Edit", "session-10", "y")
	f.write("a.c", "int employee;\nint extra;\n")
	f.toolEvent("post", "Edit", "session-1", "")
	f.expectEditorSources()
	f.toolEvent("post", "Bash", "session-1", "")
	f.commit(model.CategoryHumanPure, model.CategoryAIPure)
}
