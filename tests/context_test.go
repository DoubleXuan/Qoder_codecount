package tests

import (
	"qoder-codecount/pkg/model"
	"strings"
	"testing"
)

func TestContextLineage(t *testing.T) {
	const ai, mod, human = model.CategoryAIPure, model.CategoryAIModified, model.CategoryHumanPure
	for _, again := range []bool{false, true} {
		name := "direct"
		if again {
			name = "after next tool"
		}
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.agent("int compute() {\nreturn 1;\n}\n")
			text := "int compute() {\nreturn 0;\n}\n" + strings.Repeat("// independent\n", 75) + "int manual() {\nreturn 1;\n}\n"
			f.write("a.c", text)
			want := []model.AttributionCategory{ai, mod, ai}
			for i := 0; i < 78; i++ {
				want = append(want, human)
			}
			if again {
				f.agent(text + "int next;\n")
				want = append(want, ai)
			}
			f.commit(want...)
		})
	}
	for _, stmt := range []string{"return;", "TRACE_ENTRY();", "int ret = 0;", "return VOS_OK;"} {
		t.Run(stmt, func(t *testing.T) {
			f := newFixture(t)
			f.agent("void original() {\n" + stmt + "\n}\n")
			f.write("a.c", "void original() {\n}\nvoid manual() {\n"+stmt+"\n}\n")
			f.commit(ai, ai, human, human, human)
		})
	}
	t.Run("moved block", func(t *testing.T) {
		f := newFixture(t)
		const body = "void f() {\nreturn;\n}\n"
		f.agent(body)
		f.write("a.c", strings.Repeat("// header\n", 75)+body)
		want := make([]model.AttributionCategory, 75)
		for i := range want {
			want[i] = human
		}
		f.commit(append(want, ai, ai, ai)...)
	})
	t.Run("split then next tool", func(t *testing.T) {
		f := newFixture(t)
		f.agent("int f() {\nreturn 2;\n}\n")
		text := "int f()\n{\nreturn 2;\n}\n"
		f.write("a.c", text)
		f.agent(text + "int extra;\n")
		f.commit(ai, ai, ai, ai, ai)
	})
	t.Run("manual insertion and repeated AI statements", func(t *testing.T) {
		f := newFixture(t)
		f.agent("void f() {\nTRACE_ENTRY();\n}\nvoid g() {\nTRACE_ENTRY();\n}\n")
		f.write("a.c", "void f() {\nmanual_action();\nTRACE_ENTRY();\n}\nvoid g() {\nTRACE_ENTRY();\n}\n")
		f.commit(ai, human, ai, ai, ai, ai, ai)
	})
	t.Run("shifted K&R to Allman brace split with header include", func(t *testing.T) {
		f := newFixture(t)
		f.agent("int f(int x) {\nreturn calc(x);\n}\n")
		f.write("a.c", "#include <stdio.h>\nint f(int x)\n{\nreturn calc(x);\n}\n")
		f.commit(human, ai, ai, ai, ai)
	})
	t.Run("shifted Allman C function with edited body", func(t *testing.T) {
		f := newFixture(t)
		f.agent("VOID fpath_init(UINT32 ulPort)\n{\nold_call(ulPort);\n}\n")
		f.write("a.c", "#include \"fpath.h\"\nVOID fpath_init(UINT32 ulPort)\n{\nnew_call(ulPort);\n}\n")
		f.commit(human, ai, ai, mod, ai)
	})
	t.Run("deleted AI comment block does not false-anchor on 4-token date comment", func(t *testing.T) {
		f := newFixture(t)
		f.agent("/**\n * \\author alice\n * \\date 2026/02/11\n * \\brief old ai helper\n */\nvoid ai_helper() {\nwork_ai();\n}\n")
		// Human replaces the file completely with their own function that happens to have the same date line
		f.write("a.c", strings.Repeat("// pad\n", 15)+"/**\n * \\author bob\n * \\date 2026/02/11\n * \\brief new manual func\n */\nvoid manual_func() {\nwork_manual();\n}\n")
		want := make([]model.AttributionCategory, 15+8)
		for i := range want {
			want[i] = human
		}
		f.commit(want...)
	})

	const aiCBlock = "" +
		"/******************************************************************************/\n" +
		"/**\n" +
		" * \\author developer_a\n" +
		" * \\date 2026/02/11\n" +
		" * \\brief 日志打印测试函数，仅打印一条测试日志\n" +
		" * \\return 无\n" +
		" * \\ingroup NIO\n" +
		" * \\remarks 其它信息\n" +
		"******************************************************************************/\n" +
		"VOID fpath_test_log_print()\n" +
		"{\n" +
		"    NIO_FLOG_MD_ERROR(\"fpath test log print, hello fpath!\\n\");\n" +
		"    return;\n" +
		"}\n"

	const pastedRenamedCBlock = "" +
		"/******************************************************************************/\n" +
		"/**\n" +
		" * \\author developer_a\n" +
		" * \\date 2026/02/11\n" +
		" * \\brief 日志打印测试函数2，仅打印一条测试日志\n" +
		" * \\return 无\n" +
		" * \\ingroup NIO\n" +
		" * \\remarks 其它信息\n" +
		"******************************************************************************/\n" +
		"VOID fpath_test_log_print2()\n" +
		"{\n" +
		"    NIO_FLOG_MD_ERROR(\"fpath test log print2, hello fpath!\\n\");\n" +
		"    return;\n" +
		"}\n"

	t.Run("human pastes modified copy ABOVE original AI function", func(t *testing.T) {
		f := newFixture(t)
		f.agent(aiCBlock)
		// Human copies aiCBlock, pastes ABOVE it, renames top copy to print2, pushing original AI block down
		combined := pastedRenamedCBlock + "\n" + aiCBlock
		f.write("a.c", combined)
		var want []model.AttributionCategory
		for i := 0; i < 14; i++ {
			want = append(want, human)
		}
		for i := 0; i < 14; i++ {
			want = append(want, ai)
		}
		f.commit(want...)
	})

	t.Run("human pastes modified copy ABOVE original AI function then runs another Agent edit", func(t *testing.T) {
		f := newFixture(t)
		f.agent(aiCBlock)
		combined := pastedRenamedCBlock + "\n" + aiCBlock
		f.write("a.c", combined)
		f.agent(combined + "\nint tail_ai = 1;\n")
		var want []model.AttributionCategory
		for i := 0; i < 14; i++ {
			want = append(want, human)
		}
		for i := 0; i < 14; i++ {
			want = append(want, ai)
		}
		want = append(want, ai)
		f.commit(want...)
	})

	t.Run("human edits 2 lines in AI function AND pastes renamed copy BELOW without block tearing or fuzzy leak", func(t *testing.T) {
		f := newFixture(t)
		f.agent(aiCBlock)
		// Human edits 2 lines in the original AI block (moderate edit -> ai_modified) AND pastes renamed print2 below
		editedOriginal := strings.Replace(aiCBlock, "VOID fpath_test_log_print()", "VOID fpath_test_log_print(UINT32 id)", 1)
		editedOriginal = strings.Replace(editedOriginal,
			`NIO_FLOG_MD_ERROR("fpath test log print, hello fpath!\n");`,
			`NIO_FLOG_MD_ERROR("fpath test log print, port=%u!\n", id);`, 1)
		f.write("a.c", editedOriginal+"\n"+pastedRenamedCBlock)
		// Top 14 lines: 12 ai_pure + 2 ai_modified; Bottom 14 lines (pasted print2): MUST ALL be 14 human_pure (0 AI / 0 AI_MOD)!
		want := []model.AttributionCategory{
			ai, ai, ai, ai, ai, ai, ai, ai, ai,
			mod, // VOID fpath_test_log_print_v1(UINT32 id)
			ai,  // {
			mod, // NIO_FLOG_MD_INFO(...)
			ai,  // return;
			ai,  // }
		}
		for i := 0; i < 14; i++ {
			want = append(want, human)
		}
		f.commit(want...)
	})

	t.Run("human deletes lines in AI function AND pastes similar copy BELOW without leftover snapshot leaking", func(t *testing.T) {
		f := newFixture(t)
		f.agent("VOID fpath_calc_rate(UINT32 port)\n{\n    UINT32 rate = query_hw_rate(port);\n    apply_qos_limit(port, rate);\n    return;\n}\n")
		// Human deletes the 2 body lines in the original AI function (replacing with totally unrelated call)
		// AND pastes a copy below (`fpath_calc_rate2` with `query_hw_rate2` / `apply_qos_limit2`, similarity > 0.90!)
		doc := "" +
			"VOID fpath_calc_rate(UINT32 port)\n{\n    reset_all();\n    return;\n}\n\n" +
			"VOID fpath_calc_rate2(UINT32 port)\n{\n    UINT32 rate = query_hw_rate2(port);\n    apply_qos_limit2(port, rate);\n    return;\n}\n"
		f.write("a.c", doc)
		// Top 5 lines: L1 ai, L2 ai, L3 human (reset_all has 0 shared tokens), L4 ai, L5 ai
		// Bottom 6 lines: ALL 6 MUST be human_pure (leftover query_hw_rate / apply_qos_limit MUST NOT leak into calc_rate2!)
		f.commit(ai, ai, human, ai, ai, human, human, human, human, human, human)
	})
}

func TestEditorLineage(t *testing.T) {
	const text = "write_log();"
	for _, first := range []bool{true, false} {
		f := newFixture(t)
		if first {
			f.editor(1, text, "completion")
		}
		f.agent(text + "\n")
		if !first {
			f.editor(1, text, "completion")
		}
		f.editor(1, text, "undo") // Undo a human edit back to the Agent's text.
		snaps, err := f.st.GetAISnapshots(runGit(t, f.dir, "rev-parse", "--show-toplevel"), "a.c")
		if err != nil || len(snaps) != 1 || snaps[0].Source != model.SourceAgent {
			t.Fatalf("first=%v: %v %v", first, snaps, err)
		}
		f.commit(model.CategoryAIPure)
	}

	t.Run("in-flight and delayed vsix echoes never clobber multi-round Agent snapshots", func(t *testing.T) {
		f := newFixture(t)
		// Round 1: Agent generates funcA
		f.agent("void funcA() {\nworkA();\n}\n")

		// Round 2: PreToolUse starts on a.c, Agent writes funcB at top pushing funcA down,
		// AND .vsix fires completion BEFORE PostToolUse runs!
		prePayload := `{"tool_name":"search_replace","cwd":"` + f.dir + `","session_id":"s2","tool_input":{"file_path":"a.c"}}`
		if err := f.rawHook("pre", prePayload); err != nil {
			t.Fatal(err)
		}
		f.write("a.c", "void funcB() {\nworkB();\n}\nvoid funcA() {\nworkA();\n}\n")
		// .vsix sees edit while PreToolUse is still in-flight!
		f.editorRange(1, 3, "void funcB() {\nworkB();\n}", "completion")
		if err := f.rawHook("post", prePayload); err != nil {
			t.Fatal(err)
		}

		// Round 3: Rapid 2nd Agent edit inserts #include at line 1, shifting funcB to 2..4,
		// and THEN delayed 400ms .vsix debounce flushes stale funcB at lines 1..3!
		f.agent("#include <stdio.h>\nvoid funcB() {\nworkB();\n}\nvoid funcA() {\nworkA();\n}\n")
		f.editorRange(1, 3, "void funcB() {\nworkB();\n}", "completion")

		root := runGit(t, f.dir, "rev-parse", "--show-toplevel")
		snaps, err := f.st.GetAISnapshots(root, "a.c")
		if err != nil || len(snaps) != 7 {
			t.Fatalf("expected all 7 Agent snapshots intact, got %d: %+v (err=%v)", len(snaps), snaps, err)
		}
		for _, s := range snaps {
			if s.Source != model.SourceAgent {
				t.Fatalf("expected SourceAgent on line %d, got %+v", s.LineNumber, s)
			}
		}
		const ai = model.CategoryAIPure
		f.commit(ai, ai, ai, ai, ai, ai, ai)
	})
}
