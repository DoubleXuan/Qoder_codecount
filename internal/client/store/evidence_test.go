package store

import (
	"path/filepath"
	"testing"

	"qoder-codecount/pkg/model"
)

func TestPublishRollsBackOnQueueFailure(t *testing.T) {
	st, e := Open(filepath.Join(t.TempDir(), "local.db"))
	if e != nil {
		t.Fatal(e)
	}
	defer st.Close()
	if e := st.AddAISnapshots([]model.AISnapshotLine{{RepoRoot: "r", FilePath: "a", LineNumber: 1, Source: model.SourceAgent, Content: "int x;"}}); e != nil {
		t.Fatal(e)
	}
	snaps, e := st.GetAISnapshots("r", "a")
	if e != nil || len(snaps) != 1 {
		t.Fatal(e)
	}
	if _, e := st.db.Exec("CREATE TRIGGER fail_queue BEFORE INSERT ON upload_queue BEGIN SELECT RAISE(ABORT,'disk full');END"); e != nil {
		t.Fatal(e)
	}
	if e = st.Publish("r", []model.CommitReport{{CommitSHA: "commit"}}, []int64{snaps[0].ID}, model.RewriteReport{}, nil, nil); e == nil {
		t.Fatal("queue should fail")
	}
	still, e := st.GetAISnapshots("r", "a")
	if e != nil || len(still) != 1 {
		t.Fatalf("consumed on failure: %v", e)
	}
	if r, e := st.GetCommitRecord("commit"); e != nil || r != nil {
		t.Fatalf("saved on failure: %v", e)
	}
}

func TestConfirmedCompletionWinsOverInference(t *testing.T) {
	st, e := Open(filepath.Join(t.TempDir(), "local.db"))
	if e != nil {
		t.Fatal(e)
	}
	defer st.Close()
	for _, tool := range []string{"inferred_completion", "inline_completion", "inferred_completion"} {
		l := model.AISnapshotLine{RepoRoot: "r", FilePath: "a", LineNumber: 1, Fingerprint: "fp", Source: model.SourceCompletion, ToolName: tool}
		if _, err := st.RecordCompletionSnapshots("r", "a", 1, 1, 0, nil, []model.AISnapshotLine{l}); err != nil {
			t.Fatal(err)
		}
	}
	lines, e := st.GetAISnapshots("r", "a")
	if e != nil || len(lines) != 1 || lines[0].ToolName != "inline_completion" {
		t.Fatalf("unexpected evidence %+v %v", lines, e)
	}
}
