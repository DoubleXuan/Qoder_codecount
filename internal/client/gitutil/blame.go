package gitutil

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"qoder-codecount/pkg/attribution"
)

type Origin struct {
	SHA  string
	Path string
	Line int
}

// DeletedOrigins resolves only the replaced ranges on the first parent. A
// missing history (shallow clone, timeout) is not evidence of AI authorship.
func DeletedOrigins(root, parent, path string, hunks []attribution.Replacement, sinceTS int64, timeout time.Duration) map[int]Origin {
	if len(hunks) == 0 || len(hunks) > 100 || timeout <= 0 {
		return nil
	}
	args := []string{"blame", "--incremental"}
	if sinceTS > 0 {
		args = append(args, fmt.Sprintf("--since=@%d", sinceTS))
	}
	for _, h := range hunks {
		args = append(args, "-L", fmt.Sprintf("%d,+%d", h.OldStart, h.OldCount))
	}
	args = append(args, parent, "--", path)
	raw, err := runGitTimeout(timeout, root, "", args...)
	if err != nil {
		return nil
	}
	out := map[int]Origin{}
	var sha string
	var orig, start, count int
	for _, row := range strings.Split(raw, "\n") {
		// Incremental blame terminates every range with its original filename;
		// the optional "previous" header is not the path for this origin.
		if filename, ok := strings.CutPrefix(row, "filename "); ok {
			if strings.HasPrefix(filename, `"`) {
				filename, _ = strconv.Unquote(filename)
			}
			if sha != "" && filename != "" {
				for i := 0; i < count; i++ {
					out[start+i] = Origin{SHA: sha, Path: filename, Line: orig + i}
				}
			}
			sha = ""
			continue
		}
		f := strings.Fields(row)
		if len(f) != 4 || (len(f[0]) != 40 && len(f[0]) != 64) {
			continue
		}
		orig, _ = strconv.Atoi(f[1])
		start, _ = strconv.Atoi(f[2])
		count, _ = strconv.Atoi(f[3])
		if orig > 0 && start > 0 && count > 0 {
			sha = f[0]
		}
	}
	return out
}
