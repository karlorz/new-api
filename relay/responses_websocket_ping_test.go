package relay

import (
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
)

func TestStartClientPingSendsPingsUntilStopped(t *testing.T) {
	clientSide, clientServer, cleanup := newTestWebSocketPair(t)
	defer cleanup()
	pings := watchTestClientPings(clientSide)

	session := &responsesWSSession{client: clientServer}
	stop := session.startClientPing(10 * time.Millisecond)
	for i := 1; i <= 2; i++ {
		select {
		case <-pings:
		case <-time.After(2 * time.Second):
			t.Fatalf("ping %d was not received", i)
		}
	}

	stop()
	stop()
	time.Sleep(50 * time.Millisecond)
	drainTestClientPings(pings)
	select {
	case <-pings:
		t.Fatal("ping received after stop")
	case <-time.After(100 * time.Millisecond):
	}

	// Stopping the pings must leave the client connection usable.
	require.NoError(t, session.writeClient(websocket.TextMessage, []byte(`{"type":"response.created"}`)))
}

func TestStartClientPingDisabled(t *testing.T) {
	clientSide, clientServer, cleanup := newTestWebSocketPair(t)
	defer cleanup()
	pings := watchTestClientPings(clientSide)

	session := &responsesWSSession{client: clientServer}
	stop := session.startClientPing(0)
	defer stop()

	select {
	case <-pings:
		t.Fatal("ping received with pings disabled")
	case <-time.After(100 * time.Millisecond):
	}
}

func watchTestClientPings(conn *websocket.Conn) <-chan struct{} {
	pings := make(chan struct{}, 16)
	conn.SetPingHandler(func(string) error {
		select {
		case pings <- struct{}{}:
		default:
		}
		return nil
	})
	go func() {
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}()
	return pings
}

func drainTestClientPings(pings <-chan struct{}) {
	for {
		select {
		case <-pings:
		default:
			return
		}
	}
}
