package websocket_producer

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	logger_wrapper "github.com/evolution-foundation/evolution-go/pkg/logger"
	"github.com/gomessguii/logger"
	"github.com/gorilla/websocket"
)

// DefaultWriteTimeout limita cada envio. Um socket travado não pode segurar a
// entrega dos demais assinantes.
const DefaultWriteTimeout = 10 * time.Second

var upgrader = websocket.Upgrader{
	ReadBufferSize:  1024,
	WriteBufferSize: 1024,
	CheckOrigin: func(r *http.Request) bool {
		return true
	},
}

// wsConn é o único escritor de um socket físico. O gorilla/websocket aceita só
// um escritor por vez, e os eventos chegam de goroutines independentes.
type wsConn struct {
	conn   *websocket.Conn
	mu     sync.Mutex
	closed atomic.Bool
}

func (c *wsConn) writeJSON(v any, timeout time.Duration) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed.Load() {
		return net.ErrClosed
	}
	if err := c.conn.SetWriteDeadline(time.Now().Add(timeout)); err != nil {
		return err
	}
	return c.conn.WriteJSON(v)
}

// close é idempotente e pode rodar em paralelo com escritas e leituras.
func (c *wsConn) close() {
	if c.closed.CompareAndSwap(false, true) {
		_ = c.conn.Close()
	}
}

type websocketProducer struct {
	mu            sync.RWMutex
	clients       map[string][]*wsConn // assinantes por instância (pode haver vários)
	broadcast     []*wsConn            // recebem eventos de todas as instâncias
	loggerWrapper *logger_wrapper.LoggerManager
	writeTimeout  time.Duration
}

func NewWebsocketProducer(loggerWrapper *logger_wrapper.LoggerManager) *websocketProducer {
	return &websocketProducer{
		clients:       make(map[string][]*wsConn),
		loggerWrapper: loggerWrapper,
		writeTimeout:  DefaultWriteTimeout,
	}
}

// ServeWs registra a conexão e bloqueia até ela fechar. A leitura serve só para
// detectar o fechamento (frames de controle são tratados pelo gorilla); dados
// recebidos do cliente são descartados. instanceId vazio assina todas as instâncias.
func ServeWs(w http.ResponseWriter, r *http.Request, instanceId string, producer *websocketProducer) {
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		logger.LogError("Erro ao fazer upgrade da conexão websocket: %v", err)
		return
	}

	c := &wsConn{conn: conn}
	producer.add(instanceId, c)
	defer func() {
		producer.remove(c)
		producer.logRemoved(instanceId)
	}()

	for {
		if _, _, err := conn.NextReader(); err != nil {
			return
		}
	}
}

// add registra a conexão: instanceId vazio vai para broadcast, senão para a instância.
func (p *websocketProducer) add(instanceID string, c *wsConn) {
	p.mu.Lock()
	if instanceID == "" {
		p.broadcast = append(p.broadcast, c)
	} else {
		p.clients[instanceID] = append(p.clients[instanceID], c)
	}
	p.mu.Unlock()
	p.logAdded(instanceID)
}

// remove tira a conexão de todas as listas, pelo ponteiro, e fecha o socket.
// Assim, um handler antigo nunca remove uma conexão que substituiu a sua.
func (p *websocketProducer) remove(c *wsConn) {
	p.mu.Lock()
	p.broadcast = slices.DeleteFunc(p.broadcast, func(x *wsConn) bool { return x == c })
	for id, list := range p.clients {
		list = slices.DeleteFunc(list, func(x *wsConn) bool { return x == c })
		if len(list) == 0 {
			delete(p.clients, id)
		} else {
			p.clients[id] = list
		}
	}
	p.mu.Unlock()
	c.close()
}

func (p *websocketProducer) logAdded(instanceID string) {
	if instanceID == "" {
		logger.LogInfo("Cliente broadcast websocket adicionado")
		return
	}
	p.loggerWrapper.GetLogger(instanceID).LogInfo("Cliente websocket adicionado para instância: %s", instanceID)
}

func (p *websocketProducer) logRemoved(instanceID string) {
	if instanceID == "" {
		logger.LogInfo("Cliente broadcast websocket removido")
		return
	}
	p.loggerWrapper.GetLogger(instanceID).LogInfo("Cliente websocket removido para instância: %s", instanceID)
}

// snapshot copia os destinatários sob o RLock; a escrita acontece fora dele.
func (p *websocketProducer) snapshot(instanceID string) []*wsConn {
	p.mu.RLock()
	defer p.mu.RUnlock()
	targets := make([]*wsConn, 0, len(p.clients[instanceID])+len(p.broadcast))
	targets = append(targets, p.clients[instanceID]...)
	targets = append(targets, p.broadcast...)
	return targets
}

// Produce envia o evento a todos os assinantes da instância e aos de broadcast.
// Os envios são paralelos e cada um tem deadline. Assinantes que falham são
// removidos. O erro retornado pode indicar entrega parcial; o evento não é reenviado.
func (p *websocketProducer) Produce(queueName string, payload []byte, instanceID string, _ string) error {
	message := map[string]interface{}{
		"queue":   strings.ToLower(queueName),
		"payload": string(payload),
	}

	targets := p.snapshot(instanceID)
	if len(targets) == 0 {
		return nil
	}

	errs := make([]error, len(targets))
	var wg sync.WaitGroup
	for i, c := range targets {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = c.writeJSON(message, p.writeTimeout)
		}()
	}
	wg.Wait()

	var failures []error
	for i, err := range errs {
		if err == nil {
			continue
		}
		p.remove(targets[i])
		p.loggerWrapper.GetLogger(instanceID).LogError("Erro ao enviar mensagem websocket: %v", err)
		failures = append(failures, fmt.Errorf("envio websocket: %w", err))
	}

	if delivered := len(targets) - len(failures); delivered > 0 {
		p.loggerWrapper.GetLogger(instanceID).LogInfo(
			"Mensagem websocket enviada para %d cliente(s) da instância %s na fila %s", delivered, instanceID, queueName)
	}

	return errors.Join(failures...)
}

// CreateGlobalQueues não faz nada para o websocket producer.
func (p *websocketProducer) CreateGlobalQueues() error {
	return nil
}
