package release

// 最小 semver 解析与约束匹配（版本发现器按 versionSource.constraint 过滤）。
// 只支持发布域用到的形态：x.y[.z][-pre][+meta]，约束为空格/逗号分隔的比较子句
// （>= <= > < = ==），空约束或 "*" 表示不过滤；不引入第三方 semver 库。

import (
	"strconv"
	"strings"
)

// SemVer 是解析后的版本（Raw 保留原始字符串）。
type SemVer struct {
	Major, Minor, Patch int
	Pre                 string
	Raw                 string
}

// ParseSemver 解析 "0.8.0" / "v1.2.3-beta.1" / "2.0"；不合法返回 false。
func ParseSemver(s string) (SemVer, bool) {
	raw := strings.TrimSpace(s)
	if raw == "" {
		return SemVer{}, false
	}
	x := strings.TrimPrefix(raw, "v")
	if i := strings.Index(x, "+"); i >= 0 {
		x = x[:i]
	}
	pre := ""
	if i := strings.Index(x, "-"); i >= 0 {
		pre = x[i+1:]
		x = x[:i]
	}
	parts := strings.Split(x, ".")
	if len(parts) < 2 || len(parts) > 3 {
		return SemVer{}, false
	}
	nums := [3]int{}
	for i, p := range parts {
		if p == "" {
			return SemVer{}, false
		}
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return SemVer{}, false
		}
		nums[i] = n
	}
	return SemVer{Major: nums[0], Minor: nums[1], Patch: nums[2], Pre: pre, Raw: raw}, true
}

// Compare 按 semver 规则比较：a<b 返回 -1，相等 0，a>b 返回 1（无预发布 > 有预发布）。
func (a SemVer) Compare(b SemVer) int {
	for _, d := range [][2]int{{a.Major, b.Major}, {a.Minor, b.Minor}, {a.Patch, b.Patch}} {
		if d[0] != d[1] {
			if d[0] < d[1] {
				return -1
			}
			return 1
		}
	}
	if a.Pre == b.Pre {
		return 0
	}
	if a.Pre == "" {
		return 1
	}
	if b.Pre == "" {
		return -1
	}
	as, bs := strings.Split(a.Pre, "."), strings.Split(b.Pre, ".")
	for i := 0; i < len(as) || i < len(bs); i++ {
		if i >= len(as) {
			return -1
		}
		if i >= len(bs) {
			return 1
		}
		an, ae := strconv.Atoi(as[i])
		bn, be := strconv.Atoi(bs[i])
		switch {
		case ae == nil && be == nil:
			if an != bn {
				if an < bn {
					return -1
				}
				return 1
			}
		case ae == nil:
			return -1
		case be == nil:
			return 1
		default:
			if as[i] != bs[i] {
				if as[i] < bs[i] {
					return -1
				}
				return 1
			}
		}
	}
	return 0
}

// MatchConstraint 判断版本是否满足约束（空 / "*" 表示全通过）。
func MatchConstraint(version, constraint string) bool {
	v, ok := ParseSemver(version)
	if !ok {
		return false
	}
	c := strings.TrimSpace(constraint)
	if c == "" || c == "*" {
		return true
	}
	fields := strings.Fields(strings.ReplaceAll(c, ",", " "))
	if len(fields) == 0 {
		return true
	}
	for i := 0; i < len(fields); i++ {
		cl := fields[i]
		op := "="
		verPart := cl
		for _, o := range []string{">=", "<=", ">", "<", "==", "="} {
			if strings.HasPrefix(cl, o) {
				op = o
				verPart = strings.TrimSpace(cl[len(o):])
				break
			}
		}
		if verPart == "" {
			if i+1 >= len(fields) {
				return false
			}
			i++
			verPart = fields[i]
		}
		w, ok := ParseSemver(verPart)
		if !ok {
			return false
		}
		cmp := v.Compare(w)
		switch op {
		case ">=":
			if cmp < 0 {
				return false
			}
		case "<=":
			if cmp > 0 {
				return false
			}
		case ">":
			if cmp <= 0 {
				return false
			}
		case "<":
			if cmp >= 0 {
				return false
			}
		case "=", "==":
			if cmp != 0 {
				return false
			}
		default:
			return false
		}
	}
	return true
}
