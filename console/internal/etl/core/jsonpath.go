package core

import (
	"strconv"
	"strings"
)

// SplitJSONPath 把 "a.b[0].c" 形式的点路径切成段（数字段 = 数组下标）。
func SplitJSONPath(p string) []string {
	if p == "" || p == "$" {
		return nil
	}
	p = strings.TrimPrefix(p, "$.")
	p = strings.TrimPrefix(p, "$")
	var segs []string
	for _, part := range strings.Split(p, ".") {
		if part == "" {
			continue
		}
		for len(part) > 0 {
			i := strings.IndexByte(part, '[')
			if i < 0 {
				segs = append(segs, part)
				break
			}
			if i > 0 {
				segs = append(segs, part[:i])
			}
			j := strings.IndexByte(part[i:], ']')
			if j < 0 {
				segs = append(segs, part[i:])
				break
			}
			segs = append(segs, part[i+1:i+j])
			part = part[i+j+1:]
		}
	}
	return segs
}

// LookupJSONPath 按点路径取值：map 段取键、数组段取数字下标；取不到返回 (nil,false)。
func LookupJSONPath(v any, segs []string) (any, bool) {
	for _, s := range segs {
		switch cur := v.(type) {
		case map[string]any:
			var ok bool
			if v, ok = cur[s]; !ok {
				return nil, false
			}
		case []any:
			i, err := strconv.Atoi(s)
			if err != nil || i < 0 || i >= len(cur) {
				return nil, false
			}
			v = cur[i]
		default:
			return nil, false
		}
	}
	return v, true
}
