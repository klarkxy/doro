package npmpkg

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
)

// maxSemverSegment is a platform-independent upper bound for numeric SemVer
// segments that fits safely in signed 32-bit int on all architectures.
const maxSemverSegment = math.MaxInt32

// Version represents a parsed Semantic Version 2.0.0 value (node-semver compatible).
type Version struct {
	Major      int
	Minor      int
	Patch      int
	Prerelease []string
	Build      []string
}

// String renders the canonical SemVer string (omitting build metadata in precedence,
// preserving it if present).
func (v Version) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%d.%d.%d", v.Major, v.Minor, v.Patch)
	if len(v.Prerelease) > 0 {
		b.WriteByte('-')
		b.WriteString(strings.Join(v.Prerelease, "."))
	}
	if len(v.Build) > 0 {
		b.WriteByte('+')
		b.WriteString(strings.Join(v.Build, "."))
	}
	return b.String()
}

// ParseVersion parses a strict SemVer version (allowing optional leading 'v' or '=').
func ParseVersion(raw string) (Version, error) {
	s := strings.TrimSpace(raw)
	for len(s) > 0 && (s[0] == 'v' || s[0] == 'V' || s[0] == '=') {
		s = strings.TrimSpace(s[1:])
	}
	if s == "" {
		return Version{}, newPkgErr(CodeSemverInvalid, ErrSemverInvalid, "", raw, "", "empty version")
	}

	var build []string
	if idx := strings.IndexByte(s, '+'); idx >= 0 {
		buildStr := s[idx+1:]
		s = s[:idx]
		if buildStr == "" {
			return Version{}, newPkgErr(CodeSemverInvalid, ErrSemverInvalid, "", raw, "", "empty build metadata")
		}
		build = strings.Split(buildStr, ".")
		for _, id := range build {
			if !isValidIdent(id) {
				return Version{}, newPkgErr(CodeSemverInvalid, ErrSemverInvalid, "", raw, "", fmt.Sprintf("invalid build identifier %q", id))
			}
		}
	}

	var prerelease []string
	if idx := strings.IndexByte(s, '-'); idx >= 0 {
		preStr := s[idx+1:]
		s = s[:idx]
		if preStr == "" {
			return Version{}, newPkgErr(CodeSemverInvalid, ErrSemverInvalid, "", raw, "", "empty prerelease")
		}
		prerelease = strings.Split(preStr, ".")
		for _, id := range prerelease {
			if !isValidIdent(id) {
				return Version{}, newPkgErr(CodeSemverInvalid, ErrSemverInvalid, "", raw, "", fmt.Sprintf("invalid prerelease identifier %q", id))
			}
			if isAllDigits(id) && len(id) > 1 && id[0] == '0' {
				return Version{}, newPkgErr(CodeSemverInvalid, ErrSemverInvalid, "", raw, "", fmt.Sprintf("leading zero in numeric prerelease %q", id))
			}
		}
	}

	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return Version{}, newPkgErr(CodeSemverInvalid, ErrSemverInvalid, "", raw, "", "version must have major.minor.patch")
	}
	major, err := parseSemverNum(parts[0])
	if err != nil {
		return Version{}, newPkgErr(CodeSemverInvalid, ErrSemverInvalid, "", raw, "", err.Error())
	}
	minor, err := parseSemverNum(parts[1])
	if err != nil {
		return Version{}, newPkgErr(CodeSemverInvalid, ErrSemverInvalid, "", raw, "", err.Error())
	}
	patch, err := parseSemverNum(parts[2])
	if err != nil {
		return Version{}, newPkgErr(CodeSemverInvalid, ErrSemverInvalid, "", raw, "", err.Error())
	}
	return Version{
		Major:      major,
		Minor:      minor,
		Patch:      patch,
		Prerelease: prerelease,
		Build:      build,
	}, nil
}

func parseSemverNum(s string) (int, error) {
	if s == "" || !isAllDigits(s) {
		return 0, fmt.Errorf("invalid numeric version segment %q", s)
	}
	if len(s) > 1 && s[0] == '0' {
		return 0, fmt.Errorf("leading zero in version segment %q", s)
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n < 0 || n > maxSemverSegment {
		return 0, fmt.Errorf("version segment out of range %q", s)
	}
	return int(n), nil
}

func incSemverSeg(n int) (int, error) {
	if n < 0 || n >= maxSemverSegment {
		return 0, fmt.Errorf("version segment %d overflows range bound", n)
	}
	return n + 1, nil
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isValidIdent(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '-') {
			return false
		}
	}
	return true
}

// CompareVersions compares a and b according to SemVer 2.0.0 / node-semver precedence.
// Build metadata is ignored for precedence.
func CompareVersions(a, b Version) int {
	if a.Major != b.Major {
		return cmpInt(a.Major, b.Major)
	}
	if a.Minor != b.Minor {
		return cmpInt(a.Minor, b.Minor)
	}
	if a.Patch != b.Patch {
		return cmpInt(a.Patch, b.Patch)
	}
	aPre, bPre := len(a.Prerelease) > 0, len(b.Prerelease) > 0
	switch {
	case !aPre && !bPre:
		return 0
	case !aPre && bPre:
		return 1 // release > prerelease
	case aPre && !bPre:
		return -1
	}
	n := min(len(a.Prerelease), len(b.Prerelease))
	for i := 0; i < n; i++ {
		ai, bi := a.Prerelease[i], b.Prerelease[i]
		if ai == bi {
			continue
		}
		aNum, bNum := isAllDigits(ai), isAllDigits(bi)
		switch {
		case aNum && bNum:
			if len(ai) != len(bi) {
				return cmpInt(len(ai), len(bi))
			}
			return strings.Compare(ai, bi)
		case aNum && !bNum:
			return -1 // numeric < non-numeric
		case !aNum && bNum:
			return 1
		default:
			return strings.Compare(ai, bi)
		}
	}
	return cmpInt(len(a.Prerelease), len(b.Prerelease))
}

func cmpInt(a, b int) int {
	if a < b {
		return -1
	}
	if a > b {
		return 1
	}
	return 0
}

type compOp uint8

const (
	opAny compOp = iota
	opEQ
	opLT
	opLTE
	opGT
	opGTE
)

type comparator struct {
	op  compOp
	ver Version
}

func (c comparator) match(v Version) bool {
	if c.op == opAny {
		return true
	}
	d := CompareVersions(v, c.ver)
	switch c.op {
	case opEQ:
		return d == 0
	case opLT:
		return d < 0
	case opLTE:
		return d <= 0
	case opGT:
		return d > 0
	case opGTE:
		return d >= 0
	default:
		return false
	}
}

// Range represents a parsed node-semver version range (OR of comparator sets).
type Range struct {
	Raw  string
	sets [][]comparator
}

// ParseRange parses a node-semver range expression (^, ~, -, x/X/*, ||, >=, <=, >, <, =).
func ParseRange(expr string) (*Range, error) {
	trimmed := strings.TrimSpace(expr)
	if trimmed == "" {
		return &Range{Raw: expr, sets: [][]comparator{{{op: opAny}}}}, nil
	}
	rawSets := strings.Split(trimmed, "||")
	sets := make([][]comparator, 0, len(rawSets))
	for _, rs := range rawSets {
		set, err := parseComparatorSet(rs)
		if err != nil {
			return nil, newPkgErr(CodeSemverInvalid, ErrSemverInvalid, "", expr, "", err.Error())
		}
		sets = append(sets, set)
	}
	return &Range{Raw: expr, sets: sets}, nil
}

// Match reports whether v satisfies the range under standard node-semver prerelease rules.
func (r *Range) Match(v Version) bool {
	if r == nil {
		return false
	}
	for _, set := range r.sets {
		if matchComparatorSet(set, v) {
			return true
		}
	}
	return false
}

func matchComparatorSet(set []comparator, v Version) bool {
	for _, c := range set {
		if !c.match(v) {
			return false
		}
	}
	if len(v.Prerelease) == 0 {
		return true
	}
	// node-semver rule: a prerelease version matches a comparator set ONLY if
	// at least one comparator in the set has a prerelease tag AND the same
	// (major, minor, patch) tuple.
	for _, c := range set {
		if c.op == opAny {
			continue
		}
		if len(c.ver.Prerelease) > 0 &&
			c.ver.Major == v.Major &&
			c.ver.Minor == v.Minor &&
			c.ver.Patch == v.Patch {
			return true
		}
	}
	return false
}

// MaxSatisfying selects the highest version in versions that matches range r.
func MaxSatisfying(versions []Version, r *Range) (Version, bool) {
	var best Version
	found := false
	for _, v := range versions {
		if !r.Match(v) {
			continue
		}
		if !found || CompareVersions(v, best) > 0 {
			best = v
			found = true
		}
	}
	return best, found
}

// MaxSatisfyingStrings parses rangeExpr and selects the highest valid version string matching it.
func MaxSatisfyingStrings(versionStrings []string, rangeExpr string) (string, bool, error) {
	r, err := ParseRange(rangeExpr)
	if err != nil {
		return "", false, err
	}
	var bestVer Version
	var bestRaw string
	found := false
	for _, raw := range versionStrings {
		v, err := ParseVersion(raw)
		if err != nil {
			continue
		}
		if !r.Match(v) {
			continue
		}
		cmp := CompareVersions(v, bestVer)
		if !found || cmp > 0 || (cmp == 0 && strings.Compare(raw, bestRaw) < 0) {
			bestVer = v
			bestRaw = raw
			found = true
		}
	}
	return bestRaw, found, nil
}

// SortVersionsDesc sorts version strings in descending SemVer precedence order.
// Valid SemVer strings always precede invalid strings, and ties are broken
// deterministically by raw version string.
func SortVersionsDesc(versions []string) {
	slices.SortFunc(versions, func(a, b string) int {
		va, ea := ParseVersion(a)
		vb, eb := ParseVersion(b)
		switch {
		case ea == nil && eb == nil:
			if c := CompareVersions(vb, va); c != 0 {
				return c
			}
			return strings.Compare(a, b)
		case ea == nil && eb != nil:
			return -1
		case ea != nil && eb == nil:
			return 1
		default:
			return strings.Compare(a, b)
		}
	})
}

type partialVer struct {
	major, minor, patch int
	hasMajor            bool
	hasMinor            bool
	hasPatch            bool
	prerelease          []string
}

func isWildcardSeg(s string) bool {
	return s == "" || s == "*" || s == "x" || s == "X"
}

func parsePartialVersion(raw string) (partialVer, error) {
	orig := strings.TrimSpace(raw)
	if orig == "" {
		return partialVer{}, fmt.Errorf("missing version operand")
	}
	s := orig
	for len(s) > 0 && (s[0] == 'v' || s[0] == 'V' || s[0] == '=') {
		s = strings.TrimSpace(s[1:])
	}
	if s == "" {
		return partialVer{}, fmt.Errorf("missing version in %q", raw)
	}
	if s == "*" || s == "x" || s == "X" {
		return partialVer{}, nil
	}
	if idx := strings.IndexByte(s, '+'); idx >= 0 {
		buildStr := s[idx+1:]
		s = s[:idx]
		if buildStr == "" {
			return partialVer{}, fmt.Errorf("empty build metadata in %q", raw)
		}
		for _, id := range strings.Split(buildStr, ".") {
			if !isValidIdent(id) {
				return partialVer{}, fmt.Errorf("invalid build identifier %q", id)
			}
		}
		if s == "" {
			return partialVer{}, fmt.Errorf("missing version before build metadata in %q", raw)
		}
	}
	var pre []string
	if idx := strings.IndexByte(s, '-'); idx >= 0 {
		preStr := s[idx+1:]
		s = s[:idx]
		if preStr == "" {
			return partialVer{}, fmt.Errorf("empty prerelease in %q", raw)
		}
		pre = strings.Split(preStr, ".")
		for _, id := range pre {
			if !isValidIdent(id) {
				return partialVer{}, fmt.Errorf("invalid prerelease identifier %q", id)
			}
			if isAllDigits(id) && len(id) > 1 && id[0] == '0' {
				return partialVer{}, fmt.Errorf("leading zero in numeric prerelease %q", id)
			}
		}
	}
	parts := strings.Split(s, ".")
	if len(parts) > 3 {
		return partialVer{}, fmt.Errorf("too many version segments in %q", raw)
	}
	var pv partialVer
	if len(parts) >= 1 && !isWildcardSeg(parts[0]) {
		n, err := parseSemverNum(parts[0])
		if err != nil {
			return partialVer{}, err
		}
		pv.major = n
		pv.hasMajor = true
	}
	if len(parts) >= 2 && !isWildcardSeg(parts[1]) {
		if !pv.hasMajor {
			return partialVer{}, fmt.Errorf("wildcard major with concrete minor in %q", raw)
		}
		n, err := parseSemverNum(parts[1])
		if err != nil {
			return partialVer{}, err
		}
		pv.minor = n
		pv.hasMinor = true
	}
	if len(parts) == 3 && !isWildcardSeg(parts[2]) {
		if !pv.hasMinor {
			return partialVer{}, fmt.Errorf("wildcard minor with concrete patch in %q", raw)
		}
		n, err := parseSemverNum(parts[2])
		if err != nil {
			return partialVer{}, err
		}
		pv.patch = n
		pv.hasPatch = true
	}
	if pv.hasPatch && len(pre) > 0 {
		pv.prerelease = pre
	} else if !pv.hasPatch && len(pre) > 0 {
		// Partial versions with prerelease (e.g. 1.2-alpha) treat missing segments as 0 per node-semver.
		pv.prerelease = pre
	}
	return pv, nil
}

func parseComparatorSet(raw string) ([]comparator, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return []comparator{{op: opAny}}, nil
	}
	tokens := tokenizeRangeSet(s)
	if len(tokens) == 0 {
		return []comparator{{op: opAny}}, nil
	}
	var out []comparator
	for i := 0; i < len(tokens); i++ {
		if i+2 < len(tokens) && tokens[i+1] == "-" && !isStandaloneOp(tokens[i]) {
			comps, err := expandHyphenRange(tokens[i], tokens[i+2])
			if err != nil {
				return nil, err
			}
			out = append(out, comps...)
			i += 2
			continue
		}
		tok := tokens[i]
		// Combine separated operator + version tokens (e.g. `>= 1.2.3`, `^ 1.0.0`).
		if isStandaloneOp(tok) && i+1 < len(tokens) {
			tok = tok + tokens[i+1]
			i++
		}
		if tok == "-" {
			return nil, fmt.Errorf("invalid hyphen range in %q", raw)
		}
		comps, err := expandSingleToken(tok)
		if err != nil {
			return nil, err
		}
		out = append(out, comps...)
	}
	if len(out) == 0 {
		return []comparator{{op: opAny}}, nil
	}
	return out, nil
}

func isStandaloneOp(tok string) bool {
	switch tok {
	case ">", "<", ">=", "<=", "=", "~", "~>", "^":
		return true
	default:
		return false
	}
}

func tokenizeRangeSet(s string) []string {
	fields := strings.Fields(s)
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		// Normalize comma-separated comparators if any (`>=1.0.0, <2.0.0`).
		for _, part := range strings.Split(f, ",") {
			part = strings.TrimSpace(part)
			if part != "" {
				out = append(out, part)
			}
		}
	}
	return out
}

func expandHyphenRange(leftRaw, rightRaw string) ([]comparator, error) {
	left, err := parsePartialVersion(leftRaw)
	if err != nil {
		return nil, err
	}
	right, err := parsePartialVersion(rightRaw)
	if err != nil {
		return nil, err
	}
	var out []comparator
	// Lower bound
	if left.hasMajor {
		out = append(out, comparator{
			op: opGTE,
			ver: Version{
				Major:      left.major,
				Minor:      left.minor,
				Patch:      left.patch,
				Prerelease: left.prerelease,
			},
		})
	} else {
		out = append(out, comparator{op: opGTE, ver: Version{}})
	}
	// Upper bound
	switch {
	case !right.hasMajor:
		// Open upper bound
	case !right.hasMinor:
		nextMajor, err := incSemverSeg(right.major)
		if err != nil {
			return nil, err
		}
		out = append(out, comparator{op: opLT, ver: Version{Major: nextMajor, Prerelease: []string{"0"}}})
	case !right.hasPatch:
		nextMinor, err := incSemverSeg(right.minor)
		if err != nil {
			return nil, err
		}
		out = append(out, comparator{op: opLT, ver: Version{Major: right.major, Minor: nextMinor, Prerelease: []string{"0"}}})
	default:
		out = append(out, comparator{
			op: opLTE,
			ver: Version{
				Major:      right.major,
				Minor:      right.minor,
				Patch:      right.patch,
				Prerelease: right.prerelease,
			},
		})
	}
	return out, nil
}

func expandSingleToken(tok string) ([]comparator, error) {
	if tok == "*" || tok == "x" || tok == "X" {
		return []comparator{{op: opAny}}, nil
	}
	switch {
	case strings.HasPrefix(tok, "^"):
		pv, err := parsePartialVersion(tok[1:])
		if err != nil {
			return nil, err
		}
		return expandCaret(pv)
	case strings.HasPrefix(tok, "~>"):
		pv, err := parsePartialVersion(tok[2:])
		if err != nil {
			return nil, err
		}
		return expandTilde(pv)
	case strings.HasPrefix(tok, "~"):
		pv, err := parsePartialVersion(tok[1:])
		if err != nil {
			return nil, err
		}
		return expandTilde(pv)
	case strings.HasPrefix(tok, ">="):
		pv, err := parsePartialVersion(tok[2:])
		if err != nil {
			return nil, err
		}
		return expandPrimitive(opGTE, pv)
	case strings.HasPrefix(tok, "<="):
		pv, err := parsePartialVersion(tok[2:])
		if err != nil {
			return nil, err
		}
		return expandPrimitive(opLTE, pv)
	case strings.HasPrefix(tok, ">"):
		pv, err := parsePartialVersion(tok[1:])
		if err != nil {
			return nil, err
		}
		return expandPrimitive(opGT, pv)
	case strings.HasPrefix(tok, "<"):
		pv, err := parsePartialVersion(tok[1:])
		if err != nil {
			return nil, err
		}
		return expandPrimitive(opLT, pv)
	case strings.HasPrefix(tok, "="):
		pv, err := parsePartialVersion(tok[1:])
		if err != nil {
			return nil, err
		}
		return expandXRange(pv)
	default:
		pv, err := parsePartialVersion(tok)
		if err != nil {
			return nil, err
		}
		return expandXRange(pv)
	}
}

func expandXRange(pv partialVer) ([]comparator, error) {
	switch {
	case !pv.hasMajor:
		return []comparator{{op: opGTE, ver: Version{}}}, nil
	case !pv.hasMinor:
		nextMajor, err := incSemverSeg(pv.major)
		if err != nil {
			return nil, err
		}
		return []comparator{
			{op: opGTE, ver: Version{Major: pv.major}},
			{op: opLT, ver: Version{Major: nextMajor, Prerelease: []string{"0"}}},
		}, nil
	case !pv.hasPatch:
		nextMinor, err := incSemverSeg(pv.minor)
		if err != nil {
			return nil, err
		}
		return []comparator{
			{op: opGTE, ver: Version{Major: pv.major, Minor: pv.minor}},
			{op: opLT, ver: Version{Major: pv.major, Minor: nextMinor, Prerelease: []string{"0"}}},
		}, nil
	default:
		return []comparator{{op: opEQ, ver: Version{Major: pv.major, Minor: pv.minor, Patch: pv.patch, Prerelease: pv.prerelease}}}, nil
	}
}

func expandTilde(pv partialVer) ([]comparator, error) {
	switch {
	case !pv.hasMajor:
		return []comparator{{op: opGTE, ver: Version{}}}, nil
	case !pv.hasMinor:
		nextMajor, err := incSemverSeg(pv.major)
		if err != nil {
			return nil, err
		}
		return []comparator{
			{op: opGTE, ver: Version{Major: pv.major}},
			{op: opLT, ver: Version{Major: nextMajor, Prerelease: []string{"0"}}},
		}, nil
	case !pv.hasPatch:
		nextMinor, err := incSemverSeg(pv.minor)
		if err != nil {
			return nil, err
		}
		return []comparator{
			{op: opGTE, ver: Version{Major: pv.major, Minor: pv.minor}},
			{op: opLT, ver: Version{Major: pv.major, Minor: nextMinor, Prerelease: []string{"0"}}},
		}, nil
	default:
		nextMinor, err := incSemverSeg(pv.minor)
		if err != nil {
			return nil, err
		}
		return []comparator{
			{op: opGTE, ver: Version{Major: pv.major, Minor: pv.minor, Patch: pv.patch, Prerelease: pv.prerelease}},
			{op: opLT, ver: Version{Major: pv.major, Minor: nextMinor, Prerelease: []string{"0"}}},
		}, nil
	}
}

func expandCaret(pv partialVer) ([]comparator, error) {
	switch {
	case !pv.hasMajor:
		return []comparator{{op: opGTE, ver: Version{}}}, nil
	case !pv.hasMinor:
		nextMajor, err := incSemverSeg(pv.major)
		if err != nil {
			return nil, err
		}
		return []comparator{
			{op: opGTE, ver: Version{Major: pv.major}},
			{op: opLT, ver: Version{Major: nextMajor, Prerelease: []string{"0"}}},
		}, nil
	case !pv.hasPatch:
		lower := Version{Major: pv.major, Minor: pv.minor}
		if pv.major == 0 {
			nextMinor, err := incSemverSeg(pv.minor)
			if err != nil {
				return nil, err
			}
			return []comparator{
				{op: opGTE, ver: lower},
				{op: opLT, ver: Version{Major: 0, Minor: nextMinor, Prerelease: []string{"0"}}},
			}, nil
		}
		nextMajor, err := incSemverSeg(pv.major)
		if err != nil {
			return nil, err
		}
		return []comparator{
			{op: opGTE, ver: lower},
			{op: opLT, ver: Version{Major: nextMajor, Prerelease: []string{"0"}}},
		}, nil
	default:
		lower := Version{Major: pv.major, Minor: pv.minor, Patch: pv.patch, Prerelease: pv.prerelease}
		var upper Version
		switch {
		case pv.major > 0:
			nextMajor, err := incSemverSeg(pv.major)
			if err != nil {
				return nil, err
			}
			upper = Version{Major: nextMajor, Prerelease: []string{"0"}}
		case pv.minor > 0:
			nextMinor, err := incSemverSeg(pv.minor)
			if err != nil {
				return nil, err
			}
			upper = Version{Major: 0, Minor: nextMinor, Prerelease: []string{"0"}}
		default:
			nextPatch, err := incSemverSeg(pv.patch)
			if err != nil {
				return nil, err
			}
			upper = Version{Major: 0, Minor: 0, Patch: nextPatch, Prerelease: []string{"0"}}
		}
		return []comparator{
			{op: opGTE, ver: lower},
			{op: opLT, ver: upper},
		}, nil
	}
}

func expandPrimitive(op compOp, pv partialVer) ([]comparator, error) {
	switch op {
	case opGTE:
		return []comparator{{op: opGTE, ver: Version{Major: pv.major, Minor: pv.minor, Patch: pv.patch, Prerelease: pv.prerelease}}}, nil
	case opGT:
		switch {
		case !pv.hasMajor:
			return []comparator{{op: opLT, ver: Version{Major: 0, Minor: 0, Patch: 0, Prerelease: []string{"0"}}}}, nil
		case !pv.hasMinor:
			nextMajor, err := incSemverSeg(pv.major)
			if err != nil {
				return nil, err
			}
			return []comparator{{op: opGTE, ver: Version{Major: nextMajor}}}, nil
		case !pv.hasPatch:
			nextMinor, err := incSemverSeg(pv.minor)
			if err != nil {
				return nil, err
			}
			return []comparator{{op: opGTE, ver: Version{Major: pv.major, Minor: nextMinor}}}, nil
		default:
			return []comparator{{op: opGT, ver: Version{Major: pv.major, Minor: pv.minor, Patch: pv.patch, Prerelease: pv.prerelease}}}, nil
		}
	case opLTE:
		switch {
		case !pv.hasMajor:
			return []comparator{{op: opGTE, ver: Version{}}}, nil
		case !pv.hasMinor:
			nextMajor, err := incSemverSeg(pv.major)
			if err != nil {
				return nil, err
			}
			return []comparator{{op: opLT, ver: Version{Major: nextMajor, Prerelease: []string{"0"}}}}, nil
		case !pv.hasPatch:
			nextMinor, err := incSemverSeg(pv.minor)
			if err != nil {
				return nil, err
			}
			return []comparator{{op: opLT, ver: Version{Major: pv.major, Minor: nextMinor, Prerelease: []string{"0"}}}}, nil
		default:
			return []comparator{{op: opLTE, ver: Version{Major: pv.major, Minor: pv.minor, Patch: pv.patch, Prerelease: pv.prerelease}}}, nil
		}
	case opLT:
		switch {
		case !pv.hasMajor:
			return []comparator{{op: opLT, ver: Version{Major: 0, Minor: 0, Patch: 0, Prerelease: []string{"0"}}}}, nil
		case !pv.hasMinor:
			return []comparator{{op: opLT, ver: Version{Major: pv.major, Prerelease: []string{"0"}}}}, nil
		case !pv.hasPatch:
			return []comparator{{op: opLT, ver: Version{Major: pv.major, Minor: pv.minor, Prerelease: []string{"0"}}}}, nil
		default:
			return []comparator{{op: opLT, ver: Version{Major: pv.major, Minor: pv.minor, Patch: pv.patch, Prerelease: pv.prerelease}}}, nil
		}
	default:
		return expandXRange(pv)
	}
}
