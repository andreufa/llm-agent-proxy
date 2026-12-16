package proxy

import "strings"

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
