package codexdesktop

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"github.com/jacobcxdev/cq/internal/dots"
)

type celsiusIncoming struct {
	kind, alias string
	socket      CelsiusSocket
	data        []byte
	err         error
	stopClose   func() bool
}

func celsiusSend(socket CelsiusSocket, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return socket.WriteMessage(websocket.TextMessage, data)
}

func celsiusSendWire(socket CelsiusSocket, wire dots.CelsiusWire) error {
	return celsiusSend(socket, []any{map[string]any{"id": wire.ID, "command": wire.Command}})
}

func (b *CelsiusBroker) handle(parent context.Context, client CelsiusSocket, grant celsiusGrant) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	primary := b.Settings.SystemAlias
	native := b.Settings.IntegrationMode == "native"
	sockets := map[string]CelsiusSocket{}
	ready, unavailable, connecting := map[string]bool{}, map[string]bool{}, map[string]bool{}
	mux := dots.NewCelsiusSession(primary, grant.owners, native)
	retries := map[string]time.Time{}
	retryDelay := map[string]time.Duration{}
	for _, alias := range dots.CelsiusAliases(primary, grant.owners) {
		if alias != primary {
			retryDelay[alias] = b.retryInitial
		}
	}
	incoming := make(chan celsiusIncoming, 512)

	defer func() {
		if recover() != nil {
			b.event(map[string]any{"celsius_broker_error_type": "panic"})
		}
		cancel()
		for _, socket := range sockets {
			socket.Close()
		}
		client.Close()
	}()
	push := func(value celsiusIncoming) bool {
		select {
		case incoming <- value:
			return true
		case <-ctx.Done():
			return false
		}
	}
	receive := func(alias string, socket CelsiusSocket) {
		socketCtx, socketCancel := context.WithCancel(ctx)
		var keepaliveFailed atomic.Bool
		stop := context.AfterFunc(socketCtx, func() { defer func() { recover() }(); socket.Close() })
		if concrete, ok := socket.(*websocket.Conn); ok {
			socketKeepalive(socketCtx, concrete, func() { keepaliveFailed.Store(true); socket.Close() })
		}
		go func() {
			started := b.now()
			var receiveErr error
			defer func() {
				if recover() != nil {
					receiveErr = errors.New("Celsius receiver panic")
				}
				socketCancel()
				stop()
				socket.Close()
				code := 0
				var closeErr *websocket.CloseError
				if errors.As(receiveErr, &closeErr) {
					code = closeErr.Code
				}
				side := "upstream"
				ownerAlias := alias
				if alias == "client" {
					side = "downstream"
					ownerAlias = primary
				}
				reason := celsiusErrorType(receiveErr)
				if keepaliveFailed.Load() {
					reason = "keepalive_failure"
				}
				if ctx.Err() != nil {
					reason = "local_disposal"
				}
				b.event(map[string]any{"celsius_connection_closed": true, "owner_alias": ownerAlias, "side": side,
					"close_code": code, "reason_type": reason, "lifetime_ms": b.now().Sub(started).Milliseconds()})
				push(celsiusIncoming{kind: "closed", alias: alias, socket: socket, err: receiveErr})
			}()
			for {
				_, data, err := socket.ReadMessage()
				if err != nil {
					receiveErr = err
					return
				}
				if !push(celsiusIncoming{kind: "data", alias: alias, socket: socket, data: data}) {
					return
				}
			}
		}()
	}
	connectSecondary := func(alias string) {
		connecting[alias] = true
		go func() {
			var socket CelsiusSocket
			defer func() {
				if recover() != nil {
					if socket != nil {
						socket.Close()
					}
					push(celsiusIncoming{kind: "connect_error", alias: alias, err: errors.New("Celsius connector panic")})
				}
			}()
			endpoint := grant.urls[alias]
			var err error
			if grant.resolve != nil {
				endpoint, err = grant.resolve(ctx, alias)
			}
			if err == nil {
				err = celsiusValidateURL(endpoint)
			}
			if err == nil {
				socket, err = b.Dial(ctx, endpoint)
			}
			if err != nil {
				if socket != nil {
					socket.Close()
				}
				push(celsiusIncoming{kind: "connect_error", alias: alias, err: err})
				return
			}
			stopClose := context.AfterFunc(ctx, func() { defer func() { recover() }(); socket.Close() })
			if !push(celsiusIncoming{kind: "connected", alias: alias, socket: socket, stopClose: stopClose}) {
				stopClose()
				socket.Close()
			}
		}()
	}
	complete := func(ack dots.CelsiusAck) map[string]any {
		object, _ := ack.Reply.(map[string]any)
		if native && ack.Command["type"] == "subscribe" && ack.Command["topic_id"] == "codex-work-usage-push-v1" && object["type"] == "subscribe" && object["recovered"] == true {
			catchups, _ := object["catchups"].([]any)
			for _, value := range catchups {
				if frame, ok := value.(map[string]any); ok {
					floorNativeUsageCreditEvent(frame)
				}
			}
		}
		b.event(map[string]any{"celsius_command_ack": ack.Command["type"], "owner_count": ack.OwnerCount, "reply_type": object["type"]})
		return map[string]any{"id": ack.ID, "reply": ack.Reply}
	}
	retire := func(alias, reason string) error {
		unavailable[alias] = true
		delete(ready, alias)
		if socket := sockets[alias]; socket != nil {
			delete(sockets, alias)
			socket.Close()
		}
		var forwarded []any
		for _, ack := range mux.Retire(alias) {
			forwarded = append(forwarded, complete(ack))
		}
		if native && !connecting[alias] {
			if _, exists := retries[alias]; !exists {
				retries[alias] = b.now().Add(retryDelay[alias])
				retryDelay[alias] = min(b.retryMaximum, retryDelay[alias]*2)
			}
		}
		b.event(map[string]any{"celsius_owner_unavailable": alias, "reason_type": reason})
		if len(forwarded) > 0 {
			return celsiusSend(client, forwarded)
		}
		return nil
	}
	for _, alias := range dots.CelsiusAliases(primary, grant.owners) {
		if native && alias != primary {
			connectSecondary(alias)
			continue
		}
		socket, err := b.Dial(ctx, grant.urls[alias])
		if err != nil {
			b.event(map[string]any{"celsius_broker_error_type": celsiusErrorType(err)})
			return
		}
		sockets[alias] = socket
		ready[alias] = true
		b.event(map[string]any{"celsius_owner_connected": alias, "upgrade_status": 101})
		receive(alias, socket)
	}
	receive("client", client)
	ticker := time.NewTicker(b.tickInterval)
	defer ticker.Stop()
	for {
		if native {
			for alias, deadline := range retries {
				if !deadline.After(b.now()) && !connecting[alias] {
					delete(retries, alias)
					connectSecondary(alias)
				}
			}
			for _, alias := range mux.Expired(b.now()) {
				if err := retire(alias, "ack_timeout"); err != nil {
					return
				}
			}
		}
		var message celsiusIncoming
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			continue
		case message = <-incoming:
		}
		source := message.alias
		switch message.kind {
		case "connected":
			delete(connecting, source)
			delete(unavailable, source)
			delete(retries, source)
			retryDelay[source] = b.retryInitial
			sockets[source] = message.socket
			ready[source] = true
			b.event(map[string]any{"celsius_owner_connected": source, "upgrade_status": 101})
			receive(source, message.socket)
			message.stopClose()
			for _, wire := range mux.Replay(source) {
				if err := celsiusSendWire(message.socket, wire); err != nil {
					if retire(source, "send_failure") != nil {
						return
					}
					break
				}
				mux.Sent(wire, b.now().Add(b.ackTimeout))
			}
			continue
		case "connect_error":
			delete(connecting, source)
			b.event(map[string]any{"celsius_receive_error_type": celsiusErrorType(message.err), "source": source})
			if !native || source == primary {
				return
			}
			if retire(source, "connect_failure") != nil {
				return
			}
			continue
		}
		if source != "client" && sockets[source] != message.socket {
			continue
		}
		if message.kind == "closed" {
			if native && source != "client" && source != primary {
				if retire(source, "upstream_closed") != nil {
					return
				}
				continue
			}
			return
		}
		value, err := dots.DecodeCelsiusFrame(message.data)
		if err != nil {
			if native && source != "client" && source != primary {
				if retire(source, "invalid_frame") != nil {
					return
				}
				continue
			}
			b.event(map[string]any{"celsius_broker_error_type": "invalid_frame"})
			return
		}
		if source == "client" {
			batch, ok := value.([]any)
			if !ok || len(batch) > 128 {
				return
			}
			for _, item := range batch {
				object, ok := item.(map[string]any)
				if !ok {
					return
				}
				command, ok := object["command"].(map[string]any)
				if !ok {
					return
				}
				nativeID, ok := celsiusID(object["id"])
				if !ok {
					return
				}
				wires, err := mux.Route(nativeID, command)
				if err != nil {
					return
				}
				for _, wire := range wires {
					alias := wire.Alias
					if wire.RetireReason != "" {
						if retire(alias, wire.RetireReason) != nil {
							return
						}
						continue
					}
					if native && unavailable[alias] {
						if wire.Required {
							if retire(alias, "owner_unavailable") != nil {
								return
							}
						}
						continue
					}
					if native && !ready[alias] {
						continue
					}
					if err := celsiusSendWire(sockets[alias], wire); err != nil {
						if !native || alias == primary {
							return
						}
						if retire(alias, "send_failure") != nil {
							return
						}
						continue
					}
					if native && alias != primary && wire.Required {
						mux.Sent(wire, b.now().Add(b.ackTimeout))
					}
				}
			}
			continue
		}
		if batch, ok := value.([]any); ok {
			var forwarded []any
			for _, item := range batch {
				frame, ok := item.(map[string]any)
				if !ok {
					continue
				}
				if reply, ok := frame["reply"]; ok {
					id, valid := celsiusID(frame["id"])
					if !valid {
						continue
					}
					if ack, done := mux.Reply(source, id, reply); done {
						forwarded = append(forwarded, complete(ack))
					}
				} else if source == primary {
					if native {
						floorNativeUsageCreditEvent(frame)
					}
					forwarded = append(forwarded, frame)
				} else if projected := mux.SecondaryFrame(frame, source); projected != nil {
					forwarded = append(forwarded, projected)
					payload := projected["payload"].(map[string]any)
					b.event(map[string]any{"celsius_secondary_event_type": payload["type"]})
				}
			}
			if len(forwarded) > 0 {
				if celsiusSend(client, forwarded) != nil {
					return
				}
			}
		} else if source == primary {
			if frame, ok := value.(map[string]any); native && ok && floorNativeUsageCreditEvent(frame) {
				if celsiusSend(client, frame) != nil {
					return
				}
			} else if client.WriteMessage(websocket.TextMessage, message.data) != nil {
				return
			}
		}
	}
}
