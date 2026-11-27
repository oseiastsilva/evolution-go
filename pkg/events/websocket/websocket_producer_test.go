package websocket_producer

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/evolution-foundation/evolution-go/pkg/config"
	logger_wrapper "github.com/evolution-foundation/evolution-go/pkg/logger"
	"github.com/gorilla/websocket"
)

func newTestProducer(t *testing.T) *websocketProducer {
	t.Helper()
	cfg := &config.Config{LogDirectory: t.TempDir()}
	return NewWebsocketProducer(logger_wrapper.NewLoggerManager(cfg))
}

// newServer expõe ServeWs para uma instância fixa ("" = broadcast).
func newServer(t *testing.T, p *websocketProducer, instanceID string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ServeWs(w, r, instanceID, p)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func dial(t *testing.T, srv *httptest.Server) *websocket.Conn {
	t.Helper()
	url := "ws" + strings.TrimPrefix(srv.URL, "http")
	conn, _, err := websocket.DefaultDialer.Dial(url, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// waitSubscribers espera a registração assíncrona do handler do servidor.
func waitSubscribers(t *testing.T, p *websocketProducer, instanceID string, want int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if len(p.snapshot(instanceID)) == want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("esperava %d assinante(s) em %q, tem %d", want, instanceID, len(p.snapshot(instanceID)))
}

func readEvent(t *testing.T, conn *websocket.Conn) map[string]any {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	var msg map[string]any
	if err := conn.ReadJSON(&msg); err != nil {
		t.Fatalf("esperava evento, erro: %v", err)
	}
	return msg
}

func expectNoEvent(t *testing.T, conn *websocket.Conn) {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	var msg map[string]any
	if err := conn.ReadJSON(&msg); err == nil {
		t.Fatalf("não esperava evento, recebeu %v", msg)
	}
}

func TestProduceReachesEverySubscriberOfTheInstance(t *testing.T) {
	p := newTestProducer(t)
	srvA := newServer(t, p, "inst-a")
	srvB := newServer(t, p, "inst-b")

	tabOne := dial(t, srvA)
	tabTwo := dial(t, srvA)
	other := dial(t, srvB)
	waitSubscribers(t, p, "inst-a", 2)
	waitSubscribers(t, p, "inst-b", 1)

	if err := p.Produce("Message", []byte(`{"x":1}`), "inst-a", ""); err != nil {
		t.Fatalf("Produce: %v", err)
	}

	for _, conn := range []*websocket.Conn{tabOne, tabTwo} {
		ev := readEvent(t, conn)
		if ev["queue"] != "message" {
			t.Fatalf("queue inesperada: %v", ev["queue"])
		}
	}
	expectNoEvent(t, other)
}

func TestBroadcastReceivesEventsFromAllInstances(t *testing.T) {
	p := newTestProducer(t)
	broadcast := dial(t, newServer(t, p, ""))
	waitSubscribers(t, p, "", 1)

	if err := p.Produce("Message", []byte(`a`), "inst-a", ""); err != nil {
		t.Fatalf("Produce a: %v", err)
	}
	if err := p.Produce("Message", []byte(`b`), "inst-b", ""); err != nil {
		t.Fatalf("Produce b: %v", err)
	}

	if got := readEvent(t, broadcast)["payload"]; got != "a" {
		t.Fatalf("payload a: %v", got)
	}
	if got := readEvent(t, broadcast)["payload"]; got != "b" {
		t.Fatalf("payload b: %v", got)
	}
}

func TestClosingOneSubscriberKeepsTheOthers(t *testing.T) {
	p := newTestProducer(t)
	srv := newServer(t, p, "inst-a")

	first := dial(t, srv)
	second := dial(t, srv)
	waitSubscribers(t, p, "inst-a", 2)

	_ = first.Close()
	waitSubscribers(t, p, "inst-a", 1)

	if err := p.Produce("Message", []byte(`ok`), "inst-a", ""); err != nil {
		t.Fatalf("Produce: %v", err)
	}
	if got := readEvent(t, second)["payload"]; got != "ok" {
		t.Fatalf("payload: %v", got)
	}
}

func TestProduceWithoutSubscribersIsNoop(t *testing.T) {
	p := newTestProducer(t)
	if err := p.Produce("Message", []byte(`x`), "ninguem", ""); err != nil {
		t.Fatalf("Produce: %v", err)
	}
}

// Um assinante que não lê estoura o deadline: sai da lista, e os demais
// continuam recebendo o evento.
func TestStalledSubscriberIsDroppedAndOthersStillReceive(t *testing.T) {
	p := newTestProducer(t)
	// Folga suficiente para o assinante saudável drenar 32MB sob -race;
	// o assinante parado nunca lê, então sempre estoura esse prazo.
	p.writeTimeout = 2 * time.Second
	srv := newServer(t, p, "inst-a")

	_ = dial(t, srv) // assinante que nunca lê
	healthy := dial(t, srv)
	waitSubscribers(t, p, "inst-a", 2)

	// Maior que os buffers TCP somados, para a escrita no socket parado bloquear.
	payload := []byte(strings.Repeat("a", 32<<20))

	type result struct {
		ev  map[string]any
		err error
	}
	got := make(chan result, 1)
	go func() {
		_ = healthy.SetReadDeadline(time.Now().Add(30 * time.Second))
		var msg map[string]any
		err := healthy.ReadJSON(&msg)
		got <- result{msg, err}
	}()

	err := p.Produce("Message", payload, "inst-a", "")
	if err == nil {
		t.Fatalf("esperava erro de entrega parcial")
	}
	waitSubscribers(t, p, "inst-a", 1)

	r := <-got
	if r.err != nil {
		t.Fatalf("assinante saudável não recebeu: %v", r.err)
	}
	if !strings.HasPrefix(r.ev["payload"].(string), "aaaa") {
		t.Fatalf("payload inesperado")
	}
}
