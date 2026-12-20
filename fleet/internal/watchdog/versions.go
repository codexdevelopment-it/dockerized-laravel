package watchdog

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// version is a dotted number inside a tag: prefix + numbers + suffix.
type version struct {
	prefix, suffix string
	nums           []int
}

var tagRe = regexp.MustCompile(`^(v?)(\d+(?:\.\d+)*)(-.*)?$`)

func parseTag(tag string) (version, bool) {
	m := tagRe.FindStringSubmatch(tag)
	if m == nil {
		return version{}, false
	}
	nums, ok := parseNums(m[2])
	return version{prefix: m[1], nums: nums, suffix: m[3]}, ok
}

func parseNums(s string) ([]int, bool) {
	var out []int
	for p := range strings.SplitSeq(s, ".") {
		n, err := strconv.Atoi(p)
		if err != nil {
			return nil, false
		}
		out = append(out, n)
	}
	return out, true
}

func (v version) number() string {
	s := make([]string, len(v.nums))
	for i, n := range v.nums {
		s[i] = strconv.Itoa(n)
	}
	return strings.Join(s, ".")
}

func (v version) String() string { return v.prefix + v.number() + v.suffix }

// newer holds the best candidates found for a version.
type newer struct{ patch, minor, major *version }

// findNewer looks for tags with the same prefix, suffix and precision as cur.
// patch: same first `line` numbers (8.5.13 -> 8.5.14 with line 2, 18.7 -> 18.8
// with line 1); minor: same major; major: anything newer.
func findNewer(tags []string, cur version, line int) newer {
	var n newer
	better := func(slot **version, v version) {
		if *slot == nil || slices.Compare(v.nums, (*slot).nums) > 0 {
			*slot = &v
		}
	}
	for _, t := range tags {
		rest, ok := strings.CutPrefix(t, cur.prefix)
		if !ok {
			continue
		}
		rest, ok = strings.CutSuffix(rest, cur.suffix)
		if !ok {
			continue
		}
		nums, ok := parseNums(rest)
		if !ok || len(nums) != len(cur.nums) || slices.Compare(nums, cur.nums) <= 0 {
			continue
		}
		v := version{cur.prefix, cur.suffix, nums}
		l := min(line, len(nums))
		switch {
		case slices.Equal(nums[:l], cur.nums[:l]):
			better(&n.patch, v)
		case nums[0] == cur.nums[0]:
			better(&n.minor, v)
		default:
			better(&n.major, v)
		}
	}
	return n
}

// olderThan compares dotted versions ("3.0.0" < "3.1.0").
func olderThan(a, b string) bool {
	x, ok1 := parseNums(a)
	y, ok2 := parseNums(b)
	return ok1 && ok2 && slices.Compare(x, y) < 0
}
