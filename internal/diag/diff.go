// Побайтовые диффы запросов: состояние «последнего тела» и сравнение.
// Состояние живёт в diag, чтобы proxy не держал два источника истины.

package diag

import "sync"

// prefixDiff — результат побайтового сравнения с прошлым телом сессии.
type PrefixDiff struct {
	First    bool   // это первый запрос сессии — сравнивать не с чем
	Diverged int    // смещение первого различия
	PrevLen  int    // длина прошлого тела
	Context  string // кусок вокруг расхождения
}

// lastBodies — тело последнего запроса каждой сессии, чтобы следующий
// ход можно было сравнить побайтово. Капа по размеру, чтобы карта не текла.
var (
	lastBodyMu sync.Mutex
	lastBodies = map[string][]byte{}
)

// DiffBodies сравнивает body с последним телом этой сессии и запоминает его.
func DiffBodies(session string, body []byte) PrefixDiff {
	lastBodyMu.Lock()
	prev, ok := lastBodies[session]
	lastBodies[session] = body
	if len(lastBodies) > 64 {
		lastBodies = make(map[string][]byte)
	}
	lastBodyMu.Unlock()

	if !ok {
		return PrefixDiff{First: true}
	}

	off := FirstDiffByte(prev, body)
	return PrefixDiff{
		Diverged: off,
		PrevLen:  len(prev),
		Context:  ContextAround(body, off),
	}
}

// lastRawBody — тело предыдущего запроса (любой сессии). Диагностика:
// показывает, что именно меняется между соседними ходами, когда findParent
// упорно возвращает known=false. Сессия не важна — агент шлёт ходы подряд.
var (
	lastRawMu   sync.Mutex
	lastRawBody []byte
)

// DiffLastRequest сравнивает тело с телом предыдущего запроса (любая сессия).
// ok=false — это первый запрос процесса, сравнивать не с чем.
func DiffLastRequest(body []byte) (prevLen, divergence int, ok bool) {
	lastRawMu.Lock()
	defer lastRawMu.Unlock()
	prev := lastRawBody
	lastRawBody = body
	if prev == nil {
		return 0, 0, false
	}
	return len(prev), FirstDiffByte(prev, body), true
}

//  кусок body вокруг смещения off (±80/120 байт), для логов.
func ContextAround(body []byte, off int) string {
	lo := off - 80
	if lo < 0 {
		lo = 0
	}
	hi := off + 120
	if hi > len(body) {
		hi = len(body)
	}
	return string(body[lo:hi])
}
