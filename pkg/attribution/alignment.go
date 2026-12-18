package attribution

import (
    "sort"
    "strings"

    "qoder-codecount/pkg/model"
)

// A match refers to physical lines. Only an equivalent brace split/join may
// consume two adjacent lines on either side of the alignment.
type lineMatch struct {
    src, dst int
    join, split bool
    score float64
    edited bool
}

type evidence struct {
    snap model.AISnapshotLine
    inherited model.AttributionCategory
    authorName, authorEmail, employeeID string
}

type target struct {
    line AddedLine
    norm, fp string
}

func targets(lines []AddedLine, ignoreBlank bool) []target {
    out := make([]target,0,len(lines))
    for _, l := range lines {
        n := NormalizeLine(l.Content)
        if n != "" || !ignoreBlank { out = append(out,target{l,n,Fingerprint(n)}) }
    }
    return out
}

// Sort by physical position, not arrival order. Streaming updates at the same
// position are one occurrence; independent identical lines remain distinct.
func sources(snaps []model.AISnapshotLine, prior []model.LineAttribution) []evidence {
    pool := make([]evidence,0,len(snaps)+len(prior))
    type key struct { line int; fp string }
    seen := make(map[key]bool)
    for _, s := range snaps {
        if s.Normalized == "" { s.Normalized = NormalizeLine(s.Content) }
        if s.Fingerprint == "" { s.Fingerprint = Fingerprint(s.Normalized) }
        k := key{s.LineNumber,s.Fingerprint}
        if s.LineNumber > 0 && seen[k] { continue }
        seen[k] = true
        pool = append(pool,evidence{snap:s})
    }
    for _, p := range prior {
        if p.Category != model.CategoryAIPure && p.Category != model.CategoryAIModified { continue }
        s := model.AISnapshotLine{GenerationID:p.GenerationID,JoinedGenerationID:p.JoinedGenerationID,LineNumber:p.LineNumber,Normalized:p.Normalized,Fingerprint:p.Fingerprint,Source:p.Source,ToolName:p.ToolName,ModelName:p.ModelName,SessionID:p.SessionID}
        if s.Fingerprint == "" { s.Fingerprint = Fingerprint(s.Normalized) }
        pool = append(pool,evidence{
            snap: s,
            inherited: p.Category,
            authorName: p.AuthorName,
            authorEmail: p.AuthorEmail,
            employeeID: p.EmployeeID,
        })
    }
    sort.SliceStable(pool,func(i,j int) bool { return pool[i].snap.LineNumber < pool[j].snap.LineNumber })
    return pool
}

// Only detach an opening brace; never strip whitespace inside literals or
// concatenate arbitrary adjacent statements to manufacture an exact match.
func withoutBrace(n string) string {
    if !strings.HasSuffix(n,"{") { return "" }
    return strings.TrimSpace(strings.TrimSuffix(n,"{"))
}

func isCommentLine(n string) bool {
    return strings.HasPrefix(n, "//") || strings.HasPrefix(n, "/*") || strings.HasPrefix(n, "*/") || strings.HasPrefix(n, "*")
}

func lineWeight(norm string) int {
    if IsTrivialLine(norm) {
        return 1
    }
    if isCommentLine(norm) {
        return 2
    }
    toks := len(tokenize(norm))
    if toks > 4 {
        toks = 4
    }
    return 3 + toks
}

// Group contiguous working-tree snapshots into physical blocks (allowing a 1-line
// blank gap skipped by IgnoreBlankLines) so a single AI block is never torn across
// two nearby copied functions.
func buildBlocks(pool []evidence) (blockOf []int, bounds [][2]int) {
    blockOf = make([]int, len(pool))
    for i := range blockOf {
        blockOf[i] = -1
    }
    for i := 0; i < len(pool); {
        if pool[i].inherited != "" || pool[i].snap.LineNumber <= 0 {
            i++
            continue
        }
        start := i
        end := i
        for end+1 < len(pool) && pool[end+1].inherited == "" && pool[end+1].snap.LineNumber > 0 &&
            pool[end+1].snap.LineNumber-pool[end].snap.LineNumber <= 2 {
            end++
        }
        bIdx := len(bounds)
        bounds = append(bounds, [2]int{start, end})
        for k := start; k <= end; k++ {
            blockOf[k] = bIdx
        }
        i = end + 1
    }
    return blockOf, bounds
}

// nearestBlockNeighbors finds the closest already-mapped lines L < i and R > i
// within the same contiguous working-tree snapshot block.
func nearestBlockNeighbors(i int, pool []evidence, mapped, blockOf []int, bounds [][2]int) (leftIdx, rightIdx int) {
    leftIdx, rightIdx = -1, -1
    b := blockOf[i]
    if b < 0 {
        return -1, -1
    }
    start, end := bounds[b][0], bounds[b][1]
    for l := i - 1; l >= start; l-- {
        if mapped[l] > 0 {
            leftIdx = l
            break
        }
    }
    for r := i + 1; r <= end; r++ {
        if mapped[r] > 0 {
            rightIdx = r
            break
        }
    }
    return leftIdx, rightIdx
}

// withinBlockEnvelope checks whether assigning pool[i] to targetLine respects
// strict monotonicity and local proximity to already-mapped lines of its block.
func withinBlockEnvelope(i, targetLine int, pool []evidence, mapped, blockOf []int, bounds [][2]int) bool {
    l, r := nearestBlockNeighbors(i, pool, mapped, blockOf, bounds)
    if l >= 0 && targetLine <= mapped[l] {
        return false
    }
    if r >= 0 && targetLine >= mapped[r] {
        return false
    }
    // If bounded on only one side, do not allow an edge line of an anchored block
    // to leap across functions into a nearby pasted copy.
    const maxEdgeSlack = 4
    if l >= 0 && r < 0 {
        expected := mapped[l] + (pool[i].snap.LineNumber - pool[l].snap.LineNumber)
        if absInt(targetLine-expected) > maxEdgeSlack {
            return false
        }
    } else if r >= 0 && l < 0 {
        expected := mapped[r] - (pool[r].snap.LineNumber - pool[i].snap.LineNumber)
        if absInt(targetLine-expected) > maxEdgeSlack {
            return false
        }
    }
    return true
}

func align(pool []evidence, dst []target, opts Options) []lineMatch {
    if len(pool)==0 || len(dst)==0 { return nil }
    if opts.MaxLineDistance<=0 { opts.MaxLineDistance = 60 }
    if opts.SimilarityThreshold<=0 { opts.SimilarityThreshold = .5 }
    at := make(map[int]int,len(dst))
    byFP := make(map[string][]int)
    freq := make(map[string]int)
    for j,d := range dst { at[d.line.LineNumber]=j; byFP[d.fp]=append(byFP[d.fp],j) }
    for _,p := range pool { freq[p.snap.Fingerprint]++ }
    used := make([]bool,len(dst))
    // Store the mapped physical position, with zero meaning not yet assigned.
    mapped := make([]int,len(pool))
    blockOf, blockBounds := buildBlocks(pool)
    var result []lineMatch
    reserve := func(m lineMatch) {
        result=append(result,m)
        mapped[m.src]=dst[m.dst].line.LineNumber
        used[m.dst]=true
        if m.join { mapped[m.src+1]=mapped[m.src] }
        if m.split { used[m.dst+1]=true; mapped[m.src]++ }
    }
    exact := func(i,j int) { reserve(lineMatch{src:i,dst:j,score:1}) }

    // Evaluate each contiguous working-tree snapshot block as a unit before
    // locking shift==0, so pasting a modified copy ABOVE the original AI block
    // does not steal the original shifted AI block's snapshots.
    blockPreferredShift := make([]int, len(blockBounds))
    for bIdx, rng := range blockBounds {
        start, end := rng[0], rng[1]
        if end <= start {
            continue
        }
        scoreShift := func(shift int) (weight, count, subst int) {
            for i := start; i <= end; i++ {
                s := pool[i].snap
                if j, ok := at[s.LineNumber+shift]; ok && !used[j] && dst[j].fp == s.Fingerprint {
                    weight += lineWeight(s.Normalized)
                    count++
                    if !IsTrivialLine(s.Normalized) && !isCommentLine(s.Normalized) {
                        subst++
                    }
                }
            }
            return weight, count, subst
        }
        baseW0, baseC0, baseSub0 := scoreShift(0)
        // Only override shift==0 when shift==0 partially matched (e.g. modified copy pasted above)
        // AND at least one substantive code line failed to match at shift==0.
        if baseC0 == 0 || baseC0 >= end-start+1 {
            continue
        }
        // Seed candidate shifts only from substantive lines that did NOT match at shift==0,
        // prioritizing low-frequency lines to guarantee O(|B|) runtime on repetitive files.
        type anchorSeed struct {
            idx  int
            freq int
        }
        var seeds []anchorSeed
        for i := start; i <= end; i++ {
            s := pool[i].snap
            if IsTrivialLine(s.Normalized) || isCommentLine(s.Normalized) {
                continue
            }
            if j, ok := at[s.LineNumber]; ok && !used[j] && dst[j].fp == s.Fingerprint {
                continue
            }
            js := byFP[s.Fingerprint]
            if len(js) > 0 && len(js) <= 16 {
                seeds = append(seeds, anchorSeed{idx: i, freq: len(js)})
            }
        }
        if len(seeds) == 0 {
            continue
        }
        sort.Slice(seeds, func(a, b int) bool {
            if seeds[a].freq != seeds[b].freq {
                return seeds[a].freq < seeds[b].freq
            }
            return seeds[a].idx < seeds[b].idx
        })
        if len(seeds) > 4 {
            seeds = seeds[:4]
        }
        var rawShifts []int
        for _, seed := range seeds {
            s := pool[seed.idx].snap
            for _, j := range byFP[s.Fingerprint] {
                sh := dst[j].line.LineNumber - s.LineNumber
                if sh != 0 {
                    rawShifts = append(rawShifts, sh)
                }
            }
        }
        if len(rawShifts) == 0 {
            continue
        }
        sort.Ints(rawShifts)
        minMajority := (end - start + 2) / 2
        bestShift := 0
        bestW, bestC, bestSub := baseW0, baseC0, baseSub0
        for idx, shift := range rawShifts {
            if idx > 0 && shift == rawShifts[idx-1] {
                continue
            }
            w, c, sub := scoreShift(shift)
            // Always compare against the fixed shift==0 baseline first
            if w <= baseW0 || sub <= baseSub0 || c <= baseC0 || c < minMajority {
                continue
            }
            // Strict total-order comparator across valid candidates:
            // weight desc -> subst desc -> count desc -> |shift| asc -> shift asc
            better := false
            if bestShift == 0 {
                better = true
            } else if w != bestW {
                better = w > bestW
            } else if sub != bestSub {
                better = sub > bestSub
            } else if c != bestC {
                better = c > bestC
            } else if absInt(shift) != absInt(bestShift) {
                better = absInt(shift) < absInt(bestShift)
            } else {
                better = shift < bestShift
            }
            if better {
                bestShift, bestW, bestC, bestSub = shift, w, c, sub
            }
        }
        blockPreferredShift[bIdx] = bestShift
    }

    for i,p := range pool {
        shift := 0
        if b := blockOf[i]; b >= 0 {
            shift = blockPreferredShift[b]
        }
        // Only lock shift != 0 in Pass 0 when the block has >= 2 matching lines at that shift
        // (single-line moved blocks still go through the stricter standalone check below).
        if shift != 0 {
            rng := blockBounds[blockOf[i]]
            if rng[1] == rng[0] {
                continue
            }
        }
        if j,ok:=at[p.snap.LineNumber+shift]; ok && !used[j] && dst[j].fp==p.snap.Fingerprint {
            exact(i,j)
        }
    }
    // A unique sequence of substantive lines (or a header with a matching
    // block boundary) establishes a displacement. A statement followed only
    // by punctuation is not enough to move it into an unrelated function.
    for i,p := range pool {
        s:=p.snap
        hasCompactFP := s.Normalized == "" && s.Fingerprint != "" && s.Fingerprint != Fingerprint("")
        if mapped[i]!=0 || (!hasCompactFP && IsTrivialLine(s.Normalized)) { continue }
        js:=byFP[s.Fingerprint]
        // Also recognize a shifted K&R header whose trailing `{` was split onto the next line by a formatter.
        if len(js)==0 && freq[s.Fingerprint]==1 {
            if wb := withoutBrace(s.Normalized); wb != "" && !IsTrivialLine(wb) {
                wbJs := byFP[Fingerprint(wb)]
                if len(wbJs) == 1 && !used[wbJs[0]] {
                    j := wbJs[0]
                    if j+1 < len(dst) && !used[j+1] && dst[j+1].line.LineNumber == dst[j].line.LineNumber+1 && dst[j+1].norm == "{" {
                        if !withinBlockEnvelope(i, dst[j].line.LineNumber, pool, mapped, blockOf, blockBounds) {
                            continue
                        }
                        shift := dst[j+1].line.LineNumber - s.LineNumber
                        supported := false
                        for _, k := range []int{i + 1, i + 2} {
                            if k >= len(pool) { continue }
                            other := pool[k].snap
                            if other.LineNumber-s.LineNumber != k-i { continue }
                            if mapped[k] != 0 && mapped[k] != other.LineNumber+shift { continue }
                            n, ok := at[other.LineNumber+shift]
                            if !ok || dst[n].fp != other.Fingerprint || (used[n] && mapped[k] != other.LineNumber+shift) { continue }
                            if !IsTrivialLine(other.Normalized) || other.Normalized == "}" { supported = true; break }
                        }
                        if supported && absInt(shift) <= opts.MaxLineDistance {
                            reserve(lineMatch{src: i, dst: j, split: true, score: 1})
                        }
                    }
                }
            }
            continue
        }
        if len(js)!=1 || freq[s.Fingerprint]!=1 || used[js[0]] { continue }
        j:=js[0]
        if !withinBlockEnvelope(i, dst[j].line.LineNumber, pool, mapped, blockOf, blockBounds) {
            continue
        }
        shift:=dst[j].line.LineNumber-s.LineNumber
        supported:=false
        for _,k:=range []int{i-1,i+1,i+2} {
            if k<0 || k>=len(pool) { continue }
            other:=pool[k].snap
            if absInt(other.LineNumber-s.LineNumber)!=absInt(k-i) { continue }
            if mapped[k] != 0 && mapped[k] != other.LineNumber+shift { continue }
            n,ok:=at[other.LineNumber+shift]
            if !ok || dst[n].fp!=other.Fingerprint || (used[n] && mapped[k]!=other.LineNumber+shift) { continue }
            if !IsTrivialLine(other.Normalized) || (withoutBrace(s.Normalized)!="" && other.Normalized=="}") { supported=true; break }
            // Support Allman-style headers (`VOID func()\n{\n...\n}`) when the matching closing `}` also aligns.
            if k==i+1 && other.Normalized=="{" && !isCommentLine(s.Normalized) {
                for m := i + 2; m < len(pool) && m <= i+6; m++ {
                    endSnap := pool[m].snap
                    if endSnap.LineNumber-s.LineNumber != m-i || endSnap.Normalized != "}" { continue }
                    if mapped[m] != 0 && mapped[m] != endSnap.LineNumber+shift { continue }
                    if endIdx, ok2 := at[endSnap.LineNumber+shift]; ok2 && dst[endIdx].norm == "}" && (!used[endIdx] || mapped[m] == endSnap.LineNumber+shift) {
                        supported = true
                        break
                    }
                }
                if supported { break }
            }
        }
        hasBlockNeighbor := (i > 0 && pool[i-1].snap.LineNumber == s.LineNumber-1) || (i+1 < len(pool) && pool[i+1].snap.LineNumber == s.LineNumber+1)
        allowStandalone := !isCommentLine(s.Normalized) && (!hasBlockNeighbor || (i == 0 || mapped[i-1] == 0))
        if supported || s.LineNumber<=0 || (allowStandalone && len(tokenize(s.Normalized))>=4 && absInt(shift)<=opts.MaxLineDistance && (i==0 || mapped[i-1]==0)) { exact(i,j) }
    }
    // Extend anchors in both directions. Never cross a matched neighboring
    // line; this also keeps duplicate statements in their own blocks.
    for _,step:=range []int{1,-1} {
        for offset:=0;offset<len(pool);offset++ {
            i:=offset
            if step<0 { i=len(pool)-1-offset }
            if mapped[i]!=0 { continue }
            s:=pool[i].snap
            pos:=s.LineNumber
            prev:=i-step
            if prev>=0 && prev<len(pool) && mapped[prev]>0 && pool[prev].snap.LineNumber+step==pos {
                pos=mapped[prev]+step
            }
            if !withinBlockEnvelope(i, pos, pool, mapped, blockOf, blockBounds) {
                continue
            }
            j,ok:=at[pos]
            if !ok || used[j] { continue }
            if dst[j].fp==s.Fingerprint { exact(i,j); continue }
            if IsTrivialLine(s.Normalized) { continue }
            if step < 0 && dst[j].norm == "{" && j > 0 && !used[j-1] && dst[j-1].line.LineNumber == pos-1 && withoutBrace(s.Normalized) == dst[j-1].norm && dst[j-1].norm != "" {
                reserve(lineMatch{src: i, dst: j - 1, split: true, score: 1})
            } else if j+1<len(dst) && !used[j+1] && dst[j+1].line.LineNumber==pos+1 && dst[j+1].norm=="{" && withoutBrace(s.Normalized)==dst[j].norm && dst[j].norm!="" {
                reserve(lineMatch{src:i,dst:j,split:true,score:1})
            } else if i+1<len(pool) && mapped[i+1]==0 && pool[i+1].snap.LineNumber==s.LineNumber+1 && pool[i+1].snap.Normalized=="{" && withoutBrace(dst[j].norm)==s.Normalized {
                reserve(lineMatch{src:i,dst:j,join:true,score:1})
            }
        }
    }
    // Close short gaps caused by deletions inside an anchored block, preferring
    // the nearest surviving statements/delimiters. Rewritten commits also carry independent historical proof.
    for i,p:=range pool {
        if mapped[i]!=0 { continue }
        s:=p.snap
        if lIdx, rIdx := nearestBlockNeighbors(i, pool, mapped, blockOf, blockBounds); lIdx >= 0 && rIdx < 0 {
            origGap := s.LineNumber - pool[lIdx].snap.LineNumber
            for shrink := 1; shrink < origGap && shrink <= 3; shrink++ {
                pos := mapped[lIdx] + origGap - shrink
                if !withinBlockEnvelope(i, pos, pool, mapped, blockOf, blockBounds) {
                    continue
                }
                if j, ok := at[pos]; ok && !used[j] && dst[j].fp == s.Fingerprint {
                    exact(i, j)
                    break
                }
            }
            if mapped[i] != 0 {
                continue
            }
        }
        if p.inherited!="" {
            js:=byFP[s.Fingerprint]
            if len(js)==1 && !used[js[0]] { exact(i,js[0]) }
        }
    }
    // Rank replacements globally before consuming any of them. Bound the
    // search by physical position or a proven displacement for moved blocks.
    type replacement struct { lineMatch; weight float64 }
    var changes []replacement
    for i,p:=range pool {
        s:=p.snap
        if mapped[i]!=0 || IsTrivialLine(s.Normalized) { continue }
        center:=s.LineNumber
        lo,hi:=0,len(dst)
        radius:=opts.MaxLineDistance
        if p.inherited!="" || s.LineNumber<=0 {
            radius=max(radius,len(dst))
        } else {
            lIdx, rIdx := nearestBlockNeighbors(i, pool, mapped, blockOf, blockBounds)
            if lIdx >= 0 {
                lo = at[mapped[lIdx]] + 1
                center = mapped[lIdx] + (s.LineNumber - pool[lIdx].snap.LineNumber)
            }
            if rIdx >= 0 {
                hi = at[mapped[rIdx]]
                if lIdx < 0 {
                    center = mapped[rIdx] - (pool[rIdx].snap.LineNumber - s.LineNumber)
                }
            }
            // If this snapshot belongs to an already-anchored block, restrict fuzzy matching
            // to its immediate local gap/edge so leftover lines never leak into a nearby pasted function.
            if lIdx >= 0 || rIdx >= 0 {
                gap := 3
                if lIdx >= 0 && rIdx >= 0 {
                    span := mapped[rIdx] - mapped[lIdx]
                    if span > gap {
                        gap = span
                    }
                }
                radius = gap
            }
        }
        start:=sort.Search(len(dst),func(j int)bool{return dst[j].line.LineNumber>=center-radius})
        var best []replacement
        for j:=max(lo,start);j<hi && dst[j].line.LineNumber<=center+radius;j++ {
            d:=dst[j]
            if used[j] || d.fp==s.Fingerprint || IsTrivialLine(d.norm) || tokenJaccard(s.Normalized,d.norm)==0 { continue }
            distance:=absInt(d.line.LineNumber-center)
            score:=Similarity(s.Normalized,d.norm)
            if score<opts.SimilarityThreshold || (distance>1 && p.inherited=="" && score<.85) { continue }
            weight:=score+.05*(1-float64(distance)/float64(max(1,radius)))
            next:=replacement{lineMatch{i,j,false,false,score,true},weight}
            k:=sort.Search(len(best),func(k int)bool{return best[k].weight<weight})
            if k>=3 { continue }
            best=append(best,replacement{})
            copy(best[k+1:],best[k:]); best[k]=next
            if len(best)>3 { best=best[:3] }
        }
        changes=append(changes,best...)
    }
    sort.SliceStable(changes, func(i, j int) bool {
        if changes[i].weight != changes[j].weight {
            return changes[i].weight > changes[j].weight
        }
        if changes[i].src != changes[j].src {
            return changes[i].src < changes[j].src
        }
        return changes[i].dst < changes[j].dst
    })
    for _,m:=range changes {
        if mapped[m.src]==0 && !used[m.dst] { reserve(m.lineMatch) }
    }
    // Snap exact neighbors (such as closing `}` or repeated statements) adjacent to newly aligned replacements.
    for _, step := range []int{1, -1} {
        for offset := 0; offset < len(pool); offset++ {
            i := offset
            if step < 0 { i = len(pool) - 1 - offset }
            if mapped[i] != 0 { continue }
            prev := i - step
            if prev < 0 || prev >= len(pool) || mapped[prev] <= 0 || pool[prev].snap.LineNumber+step != pool[i].snap.LineNumber { continue }
            if j, ok := at[mapped[prev]+step]; ok && !used[j] && dst[j].fp == pool[i].snap.Fingerprint {
                exact(i, j)
            }
        }
    }
    return result
}

// RebaseSnapshots aligns the original AI evidence to the pre-tool document,
// then carries only lines actually left untouched by this tool across the edit.
func RebaseSnapshots(prior []model.AISnapshotLine, before string, kept map[int]int, opts Options) (map[int64]int, []model.AISnapshotLine) {
    moves:=make(map[int64]int)
    for _,s:=range prior { moves[s.ID]=0 }
    pool:=sources(prior,nil)
    var old []AddedLine
    for i,line:=range splitLines(before) { old=append(old,AddedLine{i+1,line}) }
    dst:=targets(old,opts.IgnoreBlankLines)
    var reformatted []model.AISnapshotLine
    for _,m:=range align(pool,dst,opts) {
        s:=matchedSnapshot(pool,m)
        if !m.split && !m.join {
            pos:=kept[dst[m.dst].line.LineNumber]
            if pos==s.LineNumber { delete(moves,s.ID) } else { moves[s.ID]=pos }
            continue
        }
        // Replace only equivalent structural formatting. Ordinary edits keep
        // the original AI fingerprint even if a human changed the line.
        for j:=m.dst;j<=m.dst+1;j++ {
            d:=dst[j]
            if pos:=kept[d.line.LineNumber]; pos>0 {
                s.ID,s.LineNumber,s.Content,s.Normalized,s.Fingerprint=0,pos,d.line.Content,d.norm,d.fp
                reformatted=append(reformatted,s)
            }
            if !m.split { break }
        }
    }
    return moves,reformatted
}
