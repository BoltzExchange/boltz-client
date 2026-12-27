package boltz

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BoltzExchange/boltz-client/v2/internal/logger"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
)

// wsServer answers subscriptions and follows every answer with an update for
// each of the subscribed swaps.
type wsServer struct {
	*httptest.Server

	lock        sync.Mutex
	conns       []*websocket.Conn
	answerDelay time.Duration
	silent      bool
	refuse      bool
}

func newWsServer(t *testing.T) *wsServer {
	server := &wsServer{}
	server.Server = httptest.NewServer(http.HandlerFunc(server.handle))
	t.Cleanup(server.Close)
	return server
}

func (server *wsServer) handle(w http.ResponseWriter, r *http.Request) {
	server.lock.Lock()
	refuse := server.refuse
	server.lock.Unlock()
	if refuse {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer func() { _ = conn.Close() }()

	server.lock.Lock()
	server.conns = append(server.conns, conn)
	server.lock.Unlock()

	for {
		var request struct {
			Args []string `json:"args"`
		}
		if err := conn.ReadJSON(&request); err != nil {
			return
		}

		server.lock.Lock()
		delay := server.answerDelay
		server.answerDelay = 0
		silent := server.silent
		server.lock.Unlock()
		if silent {
			continue
		}
		time.Sleep(delay)

		if err := conn.WriteJSON(map[string]any{
			"event":   "subscribe",
			"channel": "swap.update",
			"args":    request.Args,
		}); err != nil {
			return
		}
		for _, id := range request.Args {
			if err := conn.WriteJSON(map[string]any{
				"event":   "update",
				"channel": "swap.update",
				"args":    []any{map[string]any{"id": id, "status": "transaction.mempool"}},
			}); err != nil {
				return
			}
		}
	}
}

// disconnect closes all connections and delays the next answer
func (server *wsServer) disconnect(answerDelay time.Duration) {
	server.lock.Lock()
	defer server.lock.Unlock()
	server.answerDelay = answerDelay
	for _, conn := range server.conns {
		_ = conn.Close()
	}
	server.conns = nil
}

func (server *wsServer) setSilent(silent bool) {
	server.lock.Lock()
	defer server.lock.Unlock()
	server.silent = silent
}

func (server *wsServer) setRefuse(refuse bool) {
	server.lock.Lock()
	defer server.lock.Unlock()
	server.refuse = refuse
}

func setupLocalWs(t *testing.T) (*wsServer, *Websocket) {
	logger.Init(logger.Options{Level: "debug"})
	server := newWsServer(t)
	api := Api{URL: server.URL}
	ws := api.NewWebsocket()
	ws.reconnectInterval = 50 * time.Millisecond
	ws.subscribeTimeout = 200 * time.Millisecond
	return server, ws
}

func requireUpdate(t *testing.T, ws *Websocket) string {
	t.Helper()
	select {
	case update := <-ws.Updates:
		return update.Id
	case <-time.After(3 * time.Second):
		require.Fail(t, "did not receive a swap update")
		return ""
	}
}

func TestWebsocketLateSubscribeAnswer(t *testing.T) {
	server, ws := setupLocalWs(t)

	require.NoError(t, ws.Subscribe([]string{"swapId"}))
	require.Equal(t, "swapId", requireUpdate(t, ws))

	// the answer on the next connection arrives after `subscribe` timed out
	server.disconnect(ws.subscribeTimeout + 25*time.Millisecond)
	require.Equal(t, "swapId", requireUpdate(t, ws))

	require.NoError(t, ws.Subscribe([]string{"anotherSwapId"}))
	require.Eventually(t, func() bool {
		return requireUpdate(t, ws) == "anotherSwapId"
	}, 3*time.Second, time.Millisecond)

	closed := make(chan error, 1)
	go func() { closed <- ws.Close() }()
	select {
	case err := <-closed:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		require.Fail(t, "websocket did not close")
	}
}

func TestWebsocketConcurrentSubscribe(t *testing.T) {
	_, ws := setupLocalWs(t)
	require.NoError(t, ws.Connect())
	conn := ws.conn

	const count = 20
	var wg sync.WaitGroup
	errs := make(chan error, count)
	for i := range count {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- ws.Subscribe([]string{fmt.Sprint(i)})
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}

	ids := map[string]bool{}
	for range count {
		ids[requireUpdate(t, ws)] = true
	}
	require.Len(t, ids, count)
	require.Same(t, conn, ws.conn, "subscribe should not reconnect")
	require.NoError(t, ws.Close())
}

func TestWebsocketAnswerOfAnotherSubscribe(t *testing.T) {
	server, ws := setupLocalWs(t)
	require.NoError(t, ws.Connect())
	server.setSilent(true)

	result := make(chan error, 1)
	go func() { result <- ws.subscribe([]string{"swapId"}) }()

	late := []byte(`{"event":"subscribe","channel":"swap.update","args":["anotherSwapId"]}`)
	for {
		select {
		case err := <-result:
			require.ErrorContains(t, err, "no answer")
			require.NoError(t, ws.Close())
			return
		case <-time.After(10 * time.Millisecond):
			require.NoError(t, ws.handleTextMessage(late))
		}
	}
}

func TestWebsocketReconnectsAfterFailedSubscribe(t *testing.T) {
	server, ws := setupLocalWs(t)

	require.NoError(t, ws.Subscribe([]string{"swapId"}))
	require.Equal(t, "swapId", requireUpdate(t, ws))

	server.setSilent(true)
	require.Error(t, ws.Subscribe([]string{"anotherSwapId"}))

	server.setSilent(false)
	require.Equal(t, "swapId", requireUpdate(t, ws))
	require.NoError(t, ws.Close())
}

func TestWebsocketReconnectsAfterFailedDial(t *testing.T) {
	server, ws := setupLocalWs(t)

	require.NoError(t, ws.Subscribe([]string{"swapId"}))
	require.Equal(t, "swapId", requireUpdate(t, ws))

	server.setSilent(true)
	server.setRefuse(true)
	require.ErrorContains(t, ws.Subscribe([]string{"anotherSwapId"}), "could not connect")

	time.Sleep(2 * ws.reconnectInterval)
	server.setSilent(false)
	server.setRefuse(false)
	require.Equal(t, "swapId", requireUpdate(t, ws))
	require.NoError(t, ws.Close())
}

func TestWebsocketStopsReconnectingWhenClosed(t *testing.T) {
	_, ws := setupLocalWs(t)
	require.NoError(t, ws.Close())

	done := make(chan struct{})
	go func() {
		ws.reconnectLoop()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		require.Fail(t, "still reconnecting")
	}
}

func TestWebsocketKeepsReplacementConnection(t *testing.T) {
	server, ws := setupLocalWs(t)
	server.setSilent(true)
	ws.swapIds = []string{"swapId"}

	result := make(chan error, 1)
	go func() { result <- ws.Connect() }()
	require.Eventually(t, ws.Connected, time.Second, time.Millisecond)

	replacement, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	require.NoError(t, err)
	ws.setConn(replacement)

	require.ErrorIs(t, <-result, errResubscribe)
	time.Sleep(2 * ws.reconnectInterval)
	ws.connLock.RLock()
	require.Same(t, replacement, ws.conn)
	ws.connLock.RUnlock()
	require.NoError(t, ws.writeJson(map[string]any{}))
	require.NoError(t, ws.Close())
}
