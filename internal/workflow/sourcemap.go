package workflow

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// OriginalSite maps a call site in the bundle ("workflow.js:14:14") back to the TypeScript
// source using the bundle's source map. It returns the input unchanged when it cannot.
func (b *Bundle) OriginalSite(site string) string {
	if b == nil || len(b.SourceMap) == 0 {
		return site
	}
	i := strings.LastIndex(site, ":")
	if i < 0 {
		return site
	}
	j := strings.LastIndex(site[:i], ":")
	if j < 0 {
		return site
	}
	line, err1 := strconv.Atoi(site[j+1 : i])
	col, err2 := strconv.Atoi(site[i+1:])
	if err1 != nil || err2 != nil {
		return site
	}
	src, ol, oc, ok := lookupSourceMap(b.SourceMap, line-1, col-1)
	if !ok {
		return site
	}
	return fmt.Sprintf("%s:%d:%d", src, ol+1, oc+1)
}

const b64 = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"

func decodeVLQ(s string) []int {
	var out []int
	shift, value := 0, 0
	for _, c := range s {
		d := strings.IndexRune(b64, c)
		if d < 0 {
			return nil
		}
		value += (d & 31) << shift
		if d&32 != 0 {
			shift += 5
			continue
		}
		v := value >> 1
		if value&1 == 1 {
			v = -v
		}
		out = append(out, v)
		shift, value = 0, 0
	}
	return out
}

// lookupSourceMap finds the segment on genLine with the greatest column <= genCol.
func lookupSourceMap(raw []byte, genLine, genCol int) (string, int, int, bool) {
	var sm struct {
		Sources  []string `json:"sources"`
		Mappings string   `json:"mappings"`
	}
	if json.Unmarshal(raw, &sm) != nil {
		return "", 0, 0, false
	}
	srcIdx, srcLine, srcCol := 0, 0, 0
	found := false
	var fs, fl, fc int
	for li, mapLine := range strings.Split(sm.Mappings, ";") {
		col := 0
		for seg := range strings.SplitSeq(mapLine, ",") {
			if seg == "" {
				continue
			}
			v := decodeVLQ(seg)
			if len(v) == 0 {
				continue
			}
			col += v[0]
			if len(v) >= 4 {
				srcIdx += v[1]
				srcLine += v[2]
				srcCol += v[3]
			}
			if li == genLine && col <= genCol && len(v) >= 4 {
				fs, fl, fc, found = srcIdx, srcLine, srcCol, true
			}
		}
		if li >= genLine {
			break
		}
	}
	if !found || fs >= len(sm.Sources) {
		return "", 0, 0, false
	}
	src := sm.Sources[fs]
	if k := strings.Index(src, ":"); k >= 0 {
		src = src[k+1:]
	}
	return src, fl, fc, true
}
