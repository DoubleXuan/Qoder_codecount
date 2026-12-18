package tests

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"testing"

	"qoder-codecount/internal/client/hook"
	"qoder-codecount/pkg/model"
)

func TestEditorRevision(t *testing.T) {
	const line = "write_log();"
	t.Run("batch undo leaves identical human neighbor alone", func(t *testing.T) {
		f := newFixture(t)
		f.write("a.c", line+"\n")
		path := filepath.Join(f.dir, "a.c")
		batch, err := json.Marshal([]model.CompletionEvent{
			{FilePath: path, StartLine: 1, EndLine: 1, Text: line, Source: "completion"},
			{FilePath: path, StartLine: 1, EndLine: 1, Source: "undo"},
			{FilePath: path, StartLine: 1, EndLine: 1, Text: line, Source: "redo"},
			{FilePath: path, StartLine: 1, EndLine: 1, Source: "undo"},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := hook.HandleRecordCompletion(f.st, f.cfg, bytes.NewReader(batch)); err != nil {
			t.Fatal(err)
		}
		f.expectEditorSources()
		f.commit(model.CategoryHumanPure)
	})
	t.Run("redo never recycles committed evidence", func(t *testing.T) {
		f := newFixture(t)
		f.editor(1, line, "completion")
		f.editor(1, "", "undo")
		f.expectEditorSources()
		f.editor(1, line, "redo")
		snap := f.expectEditorSources(model.SourceCompletion)[0]
		if err := f.st.ConsumeAISnapshotIDs([]int64{snap.ID}); err != nil {
			t.Fatal(err)
		}
		f.editor(1, line, "undo")
		f.editor(1, line, "redo")
		f.expectEditorSources()
	})
	t.Run("undo restores original Agent and redo deletion withdraws it", func(t *testing.T) {
		f := newFixture(t)
		f.agent(line + "\n")
		before := f.expectEditorSources(model.SourceAgent)[0]
		f.editor(1, "", "undo")
		f.expectEditorSources()
		f.editor(1, "  "+line, "undo")
		after := f.expectEditorSources(model.SourceAgent)[0]
		if before.ID != after.ID {
			t.Fatalf("expected original snapshot %d; got %d", before.ID, after.ID)
		}
		f.editor(1, "", "redo")
		f.expectEditorSources()
	})
	t.Run("redo cannot displace a newer Agent", func(t *testing.T) {
		f := newFixture(t)
		f.editor(1, line, "completion")
		f.editor(1, "", "undo")
		f.agent("different_call();\n")
		f.editor(1, line, "redo")
		f.expectEditorSources(model.SourceAgent)
	})
}

func (f *fixture) expectEditorSources(want ...model.SourceType) []model.AISnapshotLine {
	f.t.Helper()
	root := runGit(f.t, f.dir, "rev-parse", "--show-toplevel")
	snaps, err := f.st.GetAISnapshots(root, "a.c")
	if err != nil || len(snaps) != len(want) {
		f.t.Fatalf("expected %v, got %+v: %v", want, snaps, err)
	}
	for i, source := range want {
		if snaps[i].Source != source {
			f.t.Fatalf("expected %v, got %+v", want, snaps)
		}
	}
	return snaps
}
