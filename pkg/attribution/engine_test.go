package attribution

import (
	"testing"

	"qoder-codecount/pkg/model"
)

func TestClassifyFile_PureModifiedHumanAndSources(t *testing.T) {
	diff := FileDiff{
		FilePath: "service/calc.go",
		AddedLines: []AddedLine{
			{LineNumber: 10, Content: "\t\treturn a + b"},                         // AI agent pure (re-indented)
			{LineNumber: 11, Content: "\tresult := computeTotal(items, taxRate)"}, // AI agent modified (added taxRate arg)
			{LineNumber: 12, Content: "\tfmt.Println(\"tab completed line\")"},    // AI completion pure
			{LineNumber: 13, Content: "\t// completely custom human logic"},       // Human pure
			{LineNumber: 14, Content: "   "},                                      // Blank line (ignored)
		},
	}

	makeSnap := func(line int, content string, src model.SourceType) model.AISnapshotLine {
		norm := NormalizeLine(content)
		return model.AISnapshotLine{
			FilePath:    "service/calc.go",
			LineNumber:  line,
			Content:     content,
			Normalized:  norm,
			Fingerprint: Fingerprint(norm),
			Source:      src,
		}
	}

	snaps := []model.AISnapshotLine{
		makeSnap(10, "    return a + b", model.SourceAgent),
		makeSnap(11, "    result := computeTotal(items)", model.SourceAgent),
		makeSnap(12, "    fmt.Println(\"tab completed line\")", model.SourceCompletion),
	}

	stat, attrs := ClassifyFile(diff, snaps, DefaultOptions())
	if stat.TotalAdded != 4 {
		t.Fatalf("expected 4 total added lines (blank ignored), got %d", stat.TotalAdded)
	}
	if stat.AIPureLines != 2 {
		t.Fatalf("expected 2 ai_pure lines, got %d", stat.AIPureLines)
	}
	if stat.AgentPureLines != 1 || stat.CompletionPureLines != 1 {
		t.Fatalf("expected agent_pure=1, completion_pure=1, got %d, %d", stat.AgentPureLines, stat.CompletionPureLines)
	}
	if stat.AIModifiedLines != 1 || stat.AgentModifiedLines != 1 {
		t.Fatalf("expected ai_modified=1 (agent), got %d (agent=%d)", stat.AIModifiedLines, stat.AgentModifiedLines)
	}
	if stat.HumanPureLines != 1 {
		t.Fatalf("expected 1 human_pure line, got %d", stat.HumanPureLines)
	}
	if len(attrs) != 4 {
		t.Fatalf("expected 4 line attributions, got %d", len(attrs))
	}
	if attrs[1].Category != model.CategoryAIModified {
		t.Fatalf("expected line 11 to be ai_modified, got %s (sim=%.2f)", attrs[1].Category, attrs[1].Similarity)
	}
}

func TestComputeAddedLines(t *testing.T) {
	before := "line1\nline2\nline3\n"
	after := "line1\nline2_edited\nline2_new\nline3\n"
	added := ComputeAddedLines(before, after)
	if len(added) != 2 {
		t.Fatalf("expected 2 added lines, got %d: %+v", len(added), added)
	}
	if added[0].LineNumber != 2 || added[0].Content != "line2_edited" {
		t.Fatalf("unexpected added[0]: %+v", added[0])
	}
	if added[1].LineNumber != 3 || added[1].Content != "line2_new" {
		t.Fatalf("unexpected added[1]: %+v", added[1])
	}
}

func TestParseUnifiedDiff(t *testing.T) {
	raw := `diff --git a/main.go b/main.go
index 1111111..2222222 100644
--- a/main.go
+++ b/main.go
@@ -2,0 +3,2 @@ func main() {
+	fmt.Println("hello")
+	fmt.Println("world")
`
	diffs := ParseUnifiedDiff(raw)
	if len(diffs) != 1 {
		t.Fatalf("expected 1 file diff, got %d", len(diffs))
	}
	if diffs[0].FilePath != "main.go" || len(diffs[0].AddedLines) != 2 {
		t.Fatalf("unexpected diff: %+v", diffs[0])
	}
	if diffs[0].AddedLines[0].LineNumber != 3 || diffs[0].AddedLines[1].LineNumber != 4 {
		t.Fatalf("unexpected line numbers: %+v", diffs[0].AddedLines)
	}
}

func TestClassifyFile_HumanPastedFunctionNotPollutedByStrayTrivialSnapshots(t *testing.T) {
	// Reproduces the exact production screenshot:
	// L2033..L2046: AI-completed C function `fpath_test_log_print`
	// L2047: blank line
	// L2048..L2052: Human copy-pasted `fpath_test_log_print2`
	// Even when extra leftover `{`, `return;`, `}` snapshots exist in `ai_snapshots`,
	// L2048..L2052 MUST all be classified as human_pure!
	diff := FileDiff{
		FilePath: "fpath_log.c",
		AddedLines: []AddedLine{
			{LineNumber: 2033, Content: "/******************************************************************************/"},
			{LineNumber: 2034, Content: "/**"},
			{LineNumber: 2035, Content: " * \\author developer_a"},
			{LineNumber: 2036, Content: " * \\date 2026/02/11"},
			{LineNumber: 2037, Content: " * \\brief 日志打印测试函数，仅打印一条测试日志"},
			{LineNumber: 2038, Content: " * \\return 无"},
			{LineNumber: 2039, Content: " * \\ingroup NIO"},
			{LineNumber: 2040, Content: " * \\remarks 其它信息"},
			{LineNumber: 2041, Content: "******************************************************************************/"},
			{LineNumber: 2042, Content: "VOID fpath_test_log_print()"},
			{LineNumber: 2043, Content: "{"},
			{LineNumber: 2044, Content: `    NIO_FLOG_MD_ERROR("fpath test log print, hello fpath!\n");`},
			{LineNumber: 2045, Content: "    return;"},
			{LineNumber: 2046, Content: "}"},
			// L2047 is blank, separating the two functions
			{LineNumber: 2048, Content: "VOID fpath_test_log_print2()"},
			{LineNumber: 2049, Content: "{"},
			{LineNumber: 2050, Content: `    NIO_FLOG_MD_ERROR("fpath test log print, hello fpath!\n");`},
			{LineNumber: 2051, Content: "    return;"},
			{LineNumber: 2052, Content: "}"},
		},
	}

	makeSnap := func(ln int, s string) model.AISnapshotLine {
		norm := NormalizeLine(s)
		return model.AISnapshotLine{
			FilePath:    "fpath_log.c",
			LineNumber:  ln,
			Content:     s,
			Normalized:  norm,
			Fingerprint: Fingerprint(norm),
			Source:      model.SourceCompletion,
		}
	}

	var snaps []model.AISnapshotLine
	for _, al := range diff.AddedLines[:14] { // L2033..L2046
		snaps = append(snaps, makeSnap(al.LineNumber, al.Content))
	}
	// Simulate extra leftover `{`, `return;`, `}` completion snapshots (both distant and nearby!)
	snaps = append(snaps,
		makeSnap(500, "{"),
		makeSnap(505, "return;"),
		makeSnap(506, "}"),
		makeSnap(2043, "{"),
		makeSnap(2045, "return;"),
		makeSnap(2046, "}"),
	)

	stat, attrs := ClassifyFile(diff, snaps, DefaultOptions())
	if stat.TotalAdded != 19 || stat.AIPureLines != 14 || stat.HumanPureLines != 5 || stat.AIModifiedLines != 0 {
		t.Fatalf("expected 14 ai_pure + 5 human_pure, got total=%d ai_pure=%d ai_mod=%d human=%d",
			stat.TotalAdded, stat.AIPureLines, stat.AIModifiedLines, stat.HumanPureLines)
	}
	for _, a := range attrs {
		if a.LineNumber >= 2048 && a.Category != model.CategoryHumanPure {
			t.Fatalf("line L%d (%q) inside human-pasted function was misclassified as %s!",
				a.LineNumber, a.Normalized, a.Category)
		}
	}
}
