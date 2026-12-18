package attribution

import (
	"qoder-codecount/pkg/model"
	"testing"
)

func TestReplacementsAreRankedBeforeConsumption(t *testing.T) {
	diff := FileDiff{FilePath: "a.py", AddedLines: []AddedLine{{1, "timeout = 20"}, {2, "timeout = 100"}}}
	_, lines, consumed := ClassifyFileWithConsumed(diff, []model.AISnapshotLine{{ID: 42, LineNumber: 1, Content: "timeout = 10"}}, DefaultOptions())
	if lines[0].Category != model.CategoryHumanPure || lines[1].Category != model.CategoryAIModified || len(consumed) != 1 || consumed[0] != 42 {
		t.Fatalf("%+v consumed=%v", lines, consumed)
	}
}

func TestLiteralSpacesAndReturnValues(t *testing.T) {
	for _, pair := range [][2]string{{`msg = "a b"`, `msg = "a  b"`}, {`msg = 'a b'`, `msg = 'a  b'`}, {`tag = "a\" b"`, `tag = "a\"  b"`}, {"return true;", "return false;"}, {"return 0;", "return 1;"}} {
		stat, _ := ClassifyFile(FileDiff{AddedLines: []AddedLine{{1, pair[1]}}}, []model.AISnapshotLine{{LineNumber: 1, Content: pair[0]}}, DefaultOptions())
		if stat.AIModifiedLines != 1 {
			t.Errorf("%q => %+v", pair, stat)
		}
	}
	if NormalizeLine("\t x    =  1") != "x = 1" {
		t.Fatal("external whitespace changed")
	}
}

func TestSurvivingLineMap(t *testing.T) {
	added, kept := LineChanges("a\nb\nc\nd\n", "x\na\nc\ny\nd\n")
	if len(added) != 2 || len(kept) != 3 || kept[1] != 2 || kept[3] != 3 || kept[4] != 5 || kept[2] != 0 {
		t.Fatalf("added=%v kept=%v", added, kept)
	}
}
