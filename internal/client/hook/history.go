package hook

import (
	"time"

	"qoder-codecount/internal/client/gitutil"
	"qoder-codecount/internal/client/store"
	"qoder-codecount/pkg/attribution"
	"qoder-codecount/pkg/model"
)

type historyLookup struct {
	st           *store.Store
	root, parent string
	sinceTS      int64
	until        time.Time
	cache        map[string]map[int]model.LineAttribution
}

// Never offer every historical AI line in the file to a new insertion. Only
// look up the actual deleted lines in each replacement hunk, via their Git
// origin and the matching local report. Current tool evidence wins.
func (h *historyLookup) inherit(fd attribution.FileDiff, opts attribution.Options, stat *model.FileStat, attrs []model.LineAttribution) {
	if h.parent == "" || len(fd.Replacements) == 0 || stat.HumanPureLines == 0 {
		return
	}
	path := fd.FilePath
	if fd.OldFilePath != "" {
		path = fd.OldFilePath
	}
	origins := gitutil.DeletedOrigins(h.root, h.parent, path, fd.Replacements, h.sinceTS, time.Until(h.until))
	if len(origins) == 0 {
		return
	}
	byLine := make(map[int]int, len(attrs))
	for i, a := range attrs {
		byLine[a.LineNumber] = i
	}
	defer attribution.Recount(stat, attrs)
	for _, r := range fd.Replacements {
		if time.Now().After(h.until) {
			return
		}
		// Avoid unbounded fuzzy comparisons on whole-file rewrites.
		if r.OldCount*r.NewCount > 100000 {
			continue
		}
		var priors []model.LineAttribution
		for j := 0; j < r.OldCount; j++ {
			o, ok := origins[r.OldStart+j]
			if !ok {
				continue
			}
			key := o.SHA + ":" + o.Path
			lines, found := h.cache[key]
			if !found {
				if time.Now().After(h.until) {
					return
				}
				lines = map[int]model.LineAttribution{}
				if rec, _ := h.st.GetCommitRecordInRepo(h.root,o.SHA); rec != nil {
					for _, line := range rec.Lines {
						if line.FilePath == o.Path && line.Category != model.CategoryHumanPure {
							lines[line.LineNumber] = line
						}
					}
				}
				h.cache[key] = lines
			}
			if old, ok := lines[o.Line]; ok {
				old.LineNumber = r.NewStart + j
				priors = append(priors, old)
			}
		}
		if len(priors) == 0 {
			continue
		}
		sub := attribution.FileDiff{FilePath: fd.FilePath}
		for j := 0; j < r.NewCount; j++ {
			if i, ok := byLine[r.NewStart+j]; ok {
				sub.AddedLines = append(sub.AddedLines, attribution.AddedLine{LineNumber: r.NewStart + j, Content: attrs[i].Normalized})
			}
		}
		_, inherited := attribution.ReclassifyWithPrior(sub, priors, nil, opts)
		for _, a := range inherited {
			i := byLine[a.LineNumber]
			if a.Category == model.CategoryHumanPure || attrs[i].Category != model.CategoryHumanPure {
				continue
			}
			if a.Category == model.CategoryAIPure {
				a.Category = model.CategoryAIModified
			}
			attrs[i] = a
		}
	}
}
