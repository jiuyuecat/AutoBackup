package volume

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
)

// Type 是增量卷的类型，与卷后缀一一对应。
type Type string

const (
	// TypeBlock 是数据卷。
	TypeBlock Type = "dblock"
	// TypeIndex 是索引卷。
	TypeIndex Type = "dindex"
	// TypeList 是版本清单卷。
	TypeList Type = "dlist"
)

const (
	// dlistTimestampLen 是 dlist 名中 YYYYMMDD_HHMMSS 的固定长度。
	dlistTimestampLen = len("20060102_150405")
	// randomIDLen 是 dblock/dindex 随机标识的 hex 字符数（16 字节）。
	randomIDLen = 32
)

// Classify 按文件名后缀判断卷类型；后缀不匹配时返回 ok=false。
//
// 本函数只做后缀分类，不校验任务前缀、随机标识或时间戳格式；
// 需要严格判断“是否本任务正式卷”时使用 MatchTaskName。
func Classify(name string) (Type, bool) {
	switch {
	case strings.HasSuffix(name, dblockSuffix):
		return TypeBlock, true
	case strings.HasSuffix(name, dindexSuffix):
		return TypeIndex, true
	case strings.HasSuffix(name, dlistSuffix):
		return TypeList, true
	default:
		return "", false
	}
}

// MatchTaskName 严格判断 name 是否是 taskID 的正式卷名：
//   - dblock  {taskID}_b{32 位小写 hex}.dblock.zip
//   - dindex  {taskID}_i{32 位小写 hex}.dindex.zip
//   - dlist   {taskID}_YYYYMMDD_HHMMSS[_N].dlist.zip，N 为正整数
//
// 其他任务的卷、大小写不符的 hex、位数不足的时间戳、非纯文件名一律返回
// false。taskID 为空时返回 false。
func MatchTaskName(taskID, name string) bool {
	if taskID == "" || !ValidName(name) {
		return false
	}
	prefix := taskID + "_"
	if !strings.HasPrefix(name, prefix) {
		return false
	}
	rest := name[len(prefix):]
	typ, ok := Classify(name)
	if !ok {
		return false
	}
	switch typ {
	case TypeBlock:
		return matchRandomVolume(rest, "b", dblockSuffix)
	case TypeIndex:
		return matchRandomVolume(rest, "i", dindexSuffix)
	case TypeList:
		_, ok := parseDListSequence(rest)
		return ok
	default:
		return false
	}
}

// ParseDListSequence 解析 dlist 名中的同秒序号：无 _N 后缀返回 1，
// _2 返回 2。name 不是 taskID 的正式 dlist 名或序号无效时返回 ok=false。
func ParseDListSequence(taskID, name string) (int, bool) {
	if !MatchTaskName(taskID, name) {
		return 0, false
	}
	if typ, ok := Classify(name); !ok || typ != TypeList {
		return 0, false
	}
	return parseDListSequence(name[len(taskID)+1:])
}

// ValidName 判断 name 是否是可直接拼到目录下、不会逃出目录的纯文件名。
//
// 拒绝空名、"."/".."、路径分隔符、冒号、NUL 与非 basename；再叠加
// filepath.IsLocal 的平台规则（如 Windows 保留设备名、结尾点/空格）。
// 冒号在 Linux 上合法，但索引库卷名从不需要它，恢复/修复统一按更严格
// 规则拒绝，避免 Windows 与跨平台语义差异。
func ValidName(name string) bool {
	if name == "" || name == "." || name == ".." {
		return false
	}
	if strings.ContainsAny(name, `/\:`) || strings.ContainsRune(name, 0) {
		return false
	}
	return filepath.Base(name) == name && filepath.IsLocal(name)
}

// SafePath 校验卷名后返回它在目标目录布局中的正式路径。卷名非法时返回
// 错误，调用方不得再自行拼接路径。
func SafePath(targetDir, name string) (string, error) {
	if !ValidName(name) {
		return "", fmt.Errorf("卷名 %q 不是合法的本地文件名", name)
	}
	return Path(targetDir, name), nil
}

// matchRandomVolume 判断 rest（任务前缀之后的部分）是否为
// {marker}{32 位小写 hex}{suffix}。
func matchRandomVolume(rest, marker, suffix string) bool {
	if !strings.HasSuffix(rest, suffix) {
		return false
	}
	body := rest[:len(rest)-len(suffix)]
	if !strings.HasPrefix(body, marker) {
		return false
	}
	id := body[len(marker):]
	if len(id) != randomIDLen {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// parseDListSequence 解析 dlist 名中任务前缀之后的部分：
// YYYYMMDD_HHMMSS 或 YYYYMMDD_HHMMSS_N（N 为正整数）。
func parseDListSequence(rest string) (int, bool) {
	if !strings.HasSuffix(rest, dlistSuffix) {
		return 0, false
	}
	body := rest[:len(rest)-len(dlistSuffix)]
	if len(body) < dlistTimestampLen {
		return 0, false
	}
	stamp := body[:dlistTimestampLen]
	if !isDigits(stamp[:8]) || stamp[8] != '_' || !isDigits(stamp[9:]) {
		return 0, false
	}
	tail := body[dlistTimestampLen:]
	if tail == "" {
		return 1, true
	}
	if !strings.HasPrefix(tail, "_") {
		return 0, false
	}
	digits := tail[1:]
	if digits == "" || !isDigits(digits) {
		return 0, false
	}
	seq, err := strconv.Atoi(digits)
	if err != nil || seq <= 0 {
		return 0, false
	}
	return seq, true
}

// isDigits 判断 ASCII 数字串非空且全部为 0-9。
func isDigits(value string) bool {
	if value == "" {
		return false
	}
	for i := 0; i < len(value); i++ {
		if value[i] < '0' || value[i] > '9' {
			return false
		}
	}
	return true
}
