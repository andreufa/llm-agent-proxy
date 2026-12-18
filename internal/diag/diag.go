// Package diag — диагностические логи прокси: побайтовые диффы запросов,
// канонизация сообщений, префиксная склейка. Всё, что помогает понять,
// ГДЕ именно поведение агента разошлось с ожидаемым.
//
// Логи пишутся в стандартный log. Когда появится дашборд — сюда же
// добавится выключатель через переменную окружения (PROXY_DIAG).
package diag

import "log"

// Truncate — обрезка строки до n байт (для логов и атрибутов спанов).
func Truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// FirstDiffByte — индекс первого различающегося байта; если на общем
// префиксе строки совпадают, возвращает длину более короткой из них.
func FirstDiffByte(a, b []byte) int {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	for i := 0; i < n; i++ {
		if a[i] != b[i] {
			return i
		}
	}
	return n
}

// LogXDiff — где текущий запрос расходится с предыдущим (любой сессии).
func LogXDiff(prevLen, idx, curLen int, ctx string) {
	if idx >= curLen || idx >= prevLen {
		log.Printf("[xdiff] prefix identical prev=%d cur=%d (+%d bytes)", prevLen, curLen, curLen-prevLen)
		return
	}
	log.Printf("[xdiff] divergence_at=%d prev=%d cur=%d ctx=%q", idx, prevLen, curLen, ctx)
}

// LogCanonicalDiff — какое сообщение расходится после канонизации.
// cp и cc — уже канонизированные варианты prev/cur сообщения.
func LogCanonicalDiff(mi, total int, cp, cc []byte) {
	off := FirstDiffByte(cp, cc)
	lo, hi := off-120, off+180
	if lo < 0 {
		lo = 0
	}
	if hi > len(cc) {
		hi = len(cc)
	}
	log.Printf("[xdiff-msg] canonical divergence at message %d/%d\n  canon_prev=%s\n  canon_cur =%s\n  diff_ctx=%q",
		mi, total, Truncate(string(cp), 700), Truncate(string(cc), 700), string(cc[lo:hi]))
}

// LogPrefixCheck — результат склейки сессии по префиксу.
func LogPrefixCheck(session string, step int, known bool, prefixLen int, parentSpanID string) {
	log.Printf("[prefix-check] session=%s step=%d known=%v prefixLen=%d parentSpanID=%s",
		session, step, known, prefixLen, parentSpanID)
}

// LogByteDiff — побайтовый дифф с телом прошлого запроса этой сессии.
func LogByteDiff(session string, first bool, diverged, prevLen int, context string) {
	if first {
		log.Printf("[byte-diff] session=%s first request", session)
		return
	}
	log.Printf("[byte-diff] session=%s divergence_at=%d prev_len=%d context=%q",
		session, diverged, prevLen, context)
}
