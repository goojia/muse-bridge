package upgrade

import (
	"strconv"
	"strings"
)

// Semver 是可比较的版本号。
//
// 只保留 major.minor.patch 用于排序，预发布/构建后缀单独记在 Pre 里：
// 按 semver 的约定，同号情况下"没有后缀"的正式版比带后缀的预发布版新。
type Semver struct {
	Major int
	Minor int
	Patch int
	Pre   string
}

// ParseSemver 解析 v1.2.3 / 1.2.3 / v1.2.3-rc1 / v1.2.3-4-gabc123 这类写法。
//
// 只接受两段或三段数字：git describe 产出的 "v1.2.3-4-gabc123" 会被解析成
// 1.2.3 加后缀 "4-gabc123"（它其实是 1.2.3 之后 4 个提交，不是预发布版，
// 所以调用方要配合 IsComparable 判断能不能参与自动升级）。
func ParseSemver(s string) (Semver, bool) {
	raw := strings.TrimSpace(s)
	raw = strings.TrimPrefix(raw, "v")
	if raw == "" {
		return Semver{}, false
	}
	if i := strings.IndexByte(raw, '+'); i >= 0 {
		raw = raw[:i]
	}
	var pre string
	if i := strings.IndexByte(raw, '-'); i >= 0 {
		pre = raw[i+1:]
		raw = raw[:i]
	}
	parts := strings.Split(raw, ".")
	if len(parts) < 2 || len(parts) > 3 {
		return Semver{}, false
	}
	nums := make([]int, 3)
	for i, p := range parts {
		if p == "" {
			return Semver{}, false
		}
		v, err := strconv.Atoi(p)
		if err != nil || v < 0 {
			return Semver{}, false
		}
		nums[i] = v
	}
	return Semver{Major: nums[0], Minor: nums[1], Patch: nums[2], Pre: pre}, true
}

// Compare 比较两个版本：a 比 b 新返回 1，相同返回 0，旧返回 -1。
func Compare(a, b Semver) int {
	if c := compareInt(a.Major, b.Major); c != 0 {
		return c
	}
	if c := compareInt(a.Minor, b.Minor); c != 0 {
		return c
	}
	if c := compareInt(a.Patch, b.Patch); c != 0 {
		return c
	}
	// 同号：正式版 > 预发布版。
	switch {
	case a.Pre == "" && b.Pre == "":
		return 0
	case a.Pre == "":
		return 1
	case b.Pre == "":
		return -1
	default:
		return comparePre(a.Pre, b.Pre)
	}
}

// comparePre 比较两个预发布后缀。
//
// 不能直接用字典序：rc10 排在 rc2 前面是字典序的结果，但按版本
// 语义 rc10 更新。所以按 semver 的规则逐段比：后缀先按 "." 切段，
// 每段再把字母和数字拆开，数字段按数值比（rc2 < rc10），
// 纯数字段小于带字母的段，段数少的一方在前面都相等时更旧。
func comparePre(a, b string) int {
	as := strings.Split(a, ".")
	bs := strings.Split(b, ".")
	for i := 0; i < len(as) && i < len(bs); i++ {
		if c := comparePreIdent(as[i], bs[i]); c != 0 {
			return c
		}
	}
	return compareInt(len(as), len(bs))
}

// comparePreIdent 比较预发布后缀里的一段，如 "rc10"、"beta"、"2"。
func comparePreIdent(a, b string) int {
	aNum, bNum := isAllDigits(a), isAllDigits(b)
	switch {
	case aNum && bNum:
		return compareNumeric(a, b)
	case aNum:
		return -1 // semver：纯数字段小于带字母的段
	case bNum:
		return 1
	}
	// 两边都带字母：拆成字母/数字交替的片段逐个比，
	// 这样 "rc2" 和 "rc10" 的数字部分按数值而不是字典序比较。
	ar, br := splitRuns(a), splitRuns(b)
	for i := 0; i < len(ar) && i < len(br); i++ {
		x, y := ar[i], br[i]
		if isAllDigits(x) && isAllDigits(y) {
			if c := compareNumeric(x, y); c != 0 {
				return c
			}
			continue
		}
		if c := strings.Compare(x, y); c != 0 {
			return c
		}
	}
	return compareInt(len(ar), len(br))
}

// splitRuns 把字符串拆成连续的数字片段与非数字片段，如 "rc10" -> ["rc", "10"]。
func splitRuns(s string) []string {
	var runs []string
	start := 0
	for i := 1; i < len(s); i++ {
		if isDigit(s[i]) != isDigit(s[start]) {
			runs = append(runs, s[start:i])
			start = i
		}
	}
	return append(runs, s[start:])
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if !isDigit(s[i]) {
			return false
		}
	}
	return true
}

// compareNumeric 按数值比较两串数字。先剥掉前导零再比长度，
// 避免转 int 时溢出（后缀里的数字再长也不会爆）。
func compareNumeric(a, b string) int {
	a = strings.TrimLeft(a, "0")
	b = strings.TrimLeft(b, "0")
	if c := compareInt(len(a), len(b)); c != 0 {
		return c
	}
	return strings.Compare(a, b)
}

func compareInt(a, b int) int {
	switch {
	case a > b:
		return 1
	case a < b:
		return -1
	default:
		return 0
	}
}

// IsCleanRelease 判断这个版本号是不是一个干净的正式发布号（无预发布后缀）。
//
// "dev"（自己 go build 出来的）、"v1.2.3-rc1"（预发布）和
// "v1.2.3-4-gabc123"（源码比 tag 新）都不算。注意这不等于"不能参与
// 自动升级"：rc 版能和正式版正常比大小，见 IsComparable。
func IsCleanRelease(v string) bool {
	sv, ok := ParseSemver(v)
	if !ok {
		return false
	}
	return sv.Pre == ""
}

// IsNewer 判断 candidate 是否比 current 新。
//
// current 无法解析时：只有字面量 "dev" 视为"任何正式版都比它新"，
// 其余（比如提交哈希）一律返回 false —— 宁可不升，也不要悄悄降级。
func IsNewer(current, candidate string) bool {
	cand, ok := ParseSemver(candidate)
	if !ok {
		return false
	}
	cur, ok := ParseSemver(current)
	if !ok {
		return isDev(current)
	}
	return Compare(cand, cur) > 0
}

// isDev 判断是不是没打 tag 直接 go build 出来的版本。
func isDev(v string) bool {
	return strings.TrimSpace(v) == "dev"
}

// IsDev 暴露给上层：dev 版本可以升级一次，之后就变成正式版号了。
func IsDev(v string) bool { return isDev(v) }

// IsComparable 判断版本号能否参与比较（能解析出 semver，或 dev）。
//
// 预发布号（v1.2.3-rc1）也算可比较：它和正式版、更高的 rc 之间
// 大小关系明确。之前把 rc 排除在外，导致升到 rc 版之后启动检查和
// 定时升级全关，只能靠手动升级脱困。
//
// 两个例外：
//   - 提交哈希（git describe --always 在没有 tag 时的输出）解析不出
//     semver，它和发布号之间没有大小关系，自动升级无法判断"是不是
//     已经是最新"，盲目每天下载一次只是白费流量；
//   - git describe 的 "v1.2.3-4-gabc123" 虽然能解析，但它实际是
//     v1.2.3 之后 4 个提交，按 semver 后缀规则会被判成"比 v1.2.3
//     旧"，自动升级会把人降级回正式版，所以同样排除。
func IsComparable(v string) bool {
	if isDev(v) {
		return true
	}
	sv, ok := ParseSemver(v)
	if !ok {
		return false
	}
	return !isGitDescribePre(sv.Pre)
}

// isGitDescribePre 判断预发布后缀是不是 git describe 产出的
// "<提交数>-g<哈希>"（可能再带 "-dirty"），而不是真正的预发布标记。
func isGitDescribePre(pre string) bool {
	parts := strings.Split(pre, "-")
	if len(parts) < 2 || len(parts) > 3 {
		return false
	}
	if !isAllDigits(parts[0]) {
		return false
	}
	hash := parts[1]
	if len(hash) < 2 || hash[0] != 'g' {
		return false
	}
	for i := 1; i < len(hash); i++ {
		c := hash[i]
		if !isDigit(c) && (c < 'a' || c > 'f') {
			return false
		}
	}
	return len(parts) == 2 || parts[2] == "dirty"
}

// NeedsUpdate 判断是否该执行一次升级（供手动升级使用）。
//
// 与 IsNewer 的区别：当前版本是提交哈希这种无法比较的版本时，
// IsNewer 返回 false（保守，不降级），但手动升级是用户的明确意愿，
// 应该允许——用户自己编译的版本换成官方发布版是合理操作。
// 自动升级请用 IsComparable 把关，不要用这个。
func NeedsUpdate(current, candidate string) bool {
	if _, ok := ParseSemver(candidate); !ok {
		return false
	}
	if IsNewer(current, candidate) {
		return true
	}
	// 当前版本解析不出 semver（提交哈希之类）时，允许手动升级。
	_, ok := ParseSemver(current)
	return !ok && !isDev(current)
}
