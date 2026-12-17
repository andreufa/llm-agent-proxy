package proxy

import (
	"encoding/json"
	"strconv"
	"strings"

	"llm.agent.proxy/internal/token"
)

// IsBareGlob — путь без явного префикса (/, ./, ../), но с glob-символами.
func IsBareGlob(path string) bool {
	if path == "" {
		return false
	}
	if strings.HasPrefix(path, "/") || strings.HasPrefix(path, "./") || strings.HasPrefix(path, "../") {
		return false
	}
	return strings.ContainsAny(path, "*?[")
}

// HasNullByte сообщает, есть ли в строке нулевой байт.
func HasNullByte(s string) bool {
	return strings.ContainsRune(s, 0)
}

// globFields — имена полей, в которых строка трактуется как путь/glob.
// pattern сюда НЕ входит: у grep_files это regex, и легитимные регэкспы
// (foo.*, [0-9]+) давали бы ложные срабатывания bare_glob.
var globFields = map[string]bool{
	"path":       true,
	"file":       true,
	"glob":       true,
	"include":    true,
	"exclude":    true,
	"query":      true,
	"extensions": true,
	"directory":  true,
	"dir":        true,
	"folder":     true,
}

// baseField возвращает имя поля из пути до значения: отрезает индексы
// массива и родительские сегменты. Например "include[0]" -> "include",
// "opts.glob" -> "glob".
func baseField(path string) string {
	seg := path
	if i := strings.IndexByte(seg, '['); i >= 0 {
		seg = seg[:i]
	}
	if i := strings.LastIndexByte(seg, '.'); i >= 0 {
		seg = seg[i+1:]
	}
	return seg
}

// walkStringValues обходит JSON-значение и вызывает visit для каждой строки,
// передавая путь до неё (например "include[0]").
func walkStringValues(v any, path string, visit func(path, val string)) {
	switch x := v.(type) {
	case string:
		visit(path, x)
	case []any:
		for i, e := range x {
			walkStringValues(e, path+"["+strconv.Itoa(i)+"]", visit)
		}
	case map[string]any:
		for k, e := range x {
			child := k
			if path != "" {
				child = path + "." + k
			}
			walkStringValues(e, child, visit)
		}
	}
}

// suspectArg — подозрительное строковое значение в аргументах инструмента.
type suspectArg struct {
	ToolName string
	Field    string
	Value    string
	Reason   string
}

// findSuspiciousArgs находит в аргументах вызовов потенциально проблемные
// строки: null-байты (в любом поле) и голые glob-пути (в полях-путях).
// Обход рекурсивный, включая элементы массивов, поэтому не зависим от
// фиксированного списка полей верхнего уровня.
func findSuspiciousArgs(calls []token.ToolCall) []suspectArg {
	var out []suspectArg
	for _, tc := range calls {
		var args any
		if err := json.Unmarshal([]byte(tc.Arguments), &args); err != nil {
			continue // аргументы не JSON — проверять нечего
		}
		walkStringValues(args, "", func(path, val string) {
			if val == "" {
				return
			}
			if HasNullByte(val) {
				out = append(out, suspectArg{ToolName: tc.Name, Field: path, Value: val, Reason: "null_byte"})
				return
			}
			if globFields[baseField(path)] && IsBareGlob(val) {
				out = append(out, suspectArg{ToolName: tc.Name, Field: path, Value: val, Reason: "bare_glob"})
			}
		})
	}
	return out
}

// fixArg — починка одного значения в аргументах инструмента.
type fixArg struct {
	Field    string
	Original string
	Fixed    string
	Reason   string
}

// fixBareGlobs рекурсивно чинит голые glob-пути в JSON-значении.
// Возвращает (возможно) изменённое значение и дописывает починки в fixes.
func fixBareGlobs(v any, path string, fixes *[]fixArg) any {
	switch x := v.(type) {
	case string:
		if x != "" && globFields[baseField(path)] && IsBareGlob(x) {
			fixed := "./" + x
			*fixes = append(*fixes, fixArg{Field: path, Original: x, Fixed: fixed, Reason: "bare_glob"})
			return fixed
		}
		return x
	case []any:
		for i, e := range x {
			x[i] = fixBareGlobs(e, path+"["+strconv.Itoa(i)+"]", fixes)
		}
		return x
	case map[string]any:
		for k, e := range x {
			child := k
			if path != "" {
				child = path + "." + k
			}
			x[k] = fixBareGlobs(e, child, fixes)
		}
		return x
	default:
		return v
	}
}

// fixBareGlobArgs чинит голые glob в JSON-строке аргументов инструмента.
// Если чинить нечего, возвращает исходную строку байт в байт — здоровые
// аргументы не пере-сериализуются, чтобы не менять их формат.
func fixBareGlobArgs(argsJSON string) (string, []fixArg) {
	var v any
	if err := json.Unmarshal([]byte(argsJSON), &v); err != nil {
		return argsJSON, nil // не JSON — чинить нечего
	}
	var fixes []fixArg
	v = fixBareGlobs(v, "", &fixes)
	if len(fixes) == 0 {
		return argsJSON, nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return argsJSON, nil
	}
	return string(b), fixes
}
