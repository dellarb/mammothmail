package hermesrelay_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/dellarb/mammothmail/internal/app"
	"github.com/dellarb/mammothmail/internal/config"
	"github.com/dellarb/mammothmail/internal/cryptox"
	"github.com/dellarb/mammothmail/internal/events"
	"github.com/dellarb/mammothmail/internal/hermesrelay"
	"github.com/dellarb/mammothmail/internal/model"
	"github.com/dellarb/mammothmail/internal/store"
	"github.com/dellarb/mammothmail/tests/support/testdb"
)

type rawWS struct {
	c net.Conn
	r *bufio.Reader
}

func dialRawWS(t *testing.T, rawURL, bearer string) *rawWS {
	t.Helper()
	u, _ := url.Parse(rawURL)
	c, err := net.DialTimeout("tcp", u.Host, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	keyb := make([]byte, 16)
	rand.Read(keyb)
	key := base64.StdEncoding.EncodeToString(keyb)
	fmt.Fprintf(c, "GET %s HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: %s\r\nAuthorization: Bearer %s\r\n\r\n", u.RequestURI(), u.Host, key, bearer)
	r := bufio.NewReader(c)
	line, err := r.ReadString('\n')
	if err != nil || !strings.Contains(line, "101") {
		b, _ := io.ReadAll(r)
		t.Fatalf("upgrade %q err=%v body=%s", line, err, b)
	}
	for {
		line, _ = r.ReadString('\n')
		if line == "\r\n" {
			break
		}
	}
	return &rawWS{c: c, r: r}
}
func (w *rawWS) close() { w.c.Close() }
func (w *rawWS) writeJSON(v any) error {
	b, _ := json.Marshal(v)
	mask := make([]byte, 4)
	rand.Read(mask)
	hdr := []byte{0x81}
	n := len(b)
	if n < 126 {
		hdr = append(hdr, byte(n)|0x80)
	} else {
		hdr = append(hdr, 126|0x80, byte(n>>8), byte(n))
	}
	payload := make([]byte, n)
	for i := range b {
		payload[i] = b[i] ^ mask[i%4]
	}
	_, err := w.c.Write(append(append(hdr, mask...), payload...))
	return err
}
func (w *rawWS) readFrame() ([]byte, error) {
	_ = w.c.SetReadDeadline(time.Now().Add(5 * time.Second))
	h := make([]byte, 2)
	if _, err := io.ReadFull(w.r, h); err != nil {
		return nil, err
	}
	if h[0]&0x0f == 8 {
		return nil, io.EOF
	}
	n := uint64(h[1] & 0x7f)
	if n == 126 {
		b := make([]byte, 2)
		io.ReadFull(w.r, b)
		n = uint64(binary.BigEndian.Uint16(b))
	} else if n == 127 {
		b := make([]byte, 8)
		io.ReadFull(w.r, b)
		n = binary.BigEndian.Uint64(b)
	}
	data := make([]byte, n)
	if _, err := io.ReadFull(w.r, data); err != nil {
		return nil, err
	}
	return data, nil
}
func (w *rawWS) readJSON(v any) error {
	data, err := w.readFrame()
	if err != nil {
		return err
	}
	return json.Unmarshal(data, v)
}
func makeUpgradeTokenTest(gateway, secret string) string {
	exp := time.Now().Add(5 * time.Minute).Unix()
	signed := fmt.Sprintf("%s:%d", gateway, exp)
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(signed))
	raw := fmt.Sprintf("%s:%s", signed, hex.EncodeToString(m.Sum(nil)))
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

func TestRelayHandshakeAndBufferedInbound(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st := testdb.OpenAt(t, dir)
	defer st.Close()
	cfg := config.Config{DataDir: dir, BaseURL: "http://example.test", Mode: "selfhosted", AllowPrivateOutbound: true, AppEncryptionKey: "01234567890123456789012345678901", MaxMessageBytes: 5 << 20, DefaultQuotaBytes: 50 << 20}
	hub := events.NewHub()
	svc, err := app.New(cfg, st, hub)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := st.CreateAccountAndAdmin(ctx, "A", "admin@example.com", "correct horse battery staple", 50<<20)
	d, _ := st.CreateDomain(ctx, u.AccountID, "example.com")
	box, _ := st.CreateInbox(ctx, u.AccountID, d.ID, "hermes", "Hermes")
	rec := store.EnrollRecord{AccountID: u.AccountID, InboxID: box.ID, Name: "Hermes"}
	secret := "relay-secret-abcdefghijklmnopqrstuvwxyz"
	delivery := "delivery-secret"
	se, _ := cryptox.EncryptWithAAD(svc.EncryptionKey, []byte(secret), []byte(app.RelaySecretAAD("gateway-test")))
	de, _ := cryptox.EncryptWithAAD(svc.EncryptionKey, []byte(delivery), []byte(app.RelaySecretAAD("gateway-test")))
	conn, err := st.CreateHermesConnection(ctx, rec, "gateway-test", se, de)
	if err != nil {
		t.Fatal(err)
	}
	msg, ev, _, err := st.CommitInbound(ctx, store.InboundRecord{Inbox: box, Provider: "mailgun", ProviderDeliveryID: "relay-d1", RFCMessageID: "<r1@test>", From: model.Address{Address: "alice@outside.test"}, To: []string{box.Address}, EnvelopeTo: []string{box.Address}, Subject: "Relay test", Text: "hello hermes", RawPath: "messages/r.eml", SizeBytes: 10, ReceivedAt: time.Now().UTC()})
	if err != nil {
		t.Fatal(err)
	}
	hub.Publish(ev)
	rs := hermesrelay.New(svc)
	ts := httptest.NewServer(http.HandlerFunc(rs.ServeWebSocket))
	defer ts.Close()
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/relay"
	client := dialRawWS(t, wsURL, makeUpgradeTokenTest(conn.GatewayID, secret))
	defer client.close()
	if err = client.writeJSON(map[string]any{"type": "hello", "platform": "email", "botId": "default"}); err != nil {
		t.Fatal(err)
	}
	rawDescriptor, err := client.readFrame()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasSuffix(rawDescriptor, []byte("\n")) {
		t.Fatalf("descriptor frame must be newline-terminated: %q", rawDescriptor)
	}
	var descriptor map[string]any
	if err = json.Unmarshal(rawDescriptor, &descriptor); err != nil {
		t.Fatal(err)
	}
	if descriptor["type"] != "descriptor" {
		t.Fatalf("descriptor %#v", descriptor)
	}
	var inbound map[string]any
	if err = client.readJSON(&inbound); err != nil {
		t.Fatal(err)
	}
	if inbound["type"] != "inbound" || inbound["bufferId"] != ev.Cursor {
		t.Fatalf("inbound %#v", inbound)
	}
	e := inbound["event"].(map[string]any)
	if e["message_id"] != msg.ID {
		t.Fatalf("event %#v", e)
	}
	if err = client.writeJSON(map[string]any{"type": "inbound_ack", "bufferId": ev.Cursor}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(30 * time.Millisecond)
	updated, err := st.GetHermesConnectionByGateway(ctx, conn.GatewayID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.LastAckEventID < ev.ID {
		t.Fatalf("ack not persisted: %d", updated.LastAckEventID)
	}
	enrollmentToken, err := st.CreateRelayEnrollToken(ctx, u.AccountID, box.ID, "Hermes", store.KindHermes, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	enrollmentBody, err := json.Marshal(hermesrelay.EnrollRequest{EnrollmentToken: enrollmentToken, GatewayID: conn.GatewayID})
	if err != nil {
		t.Fatal(err)
	}
	enrollment := httptest.NewRequest(http.MethodPost, "/relay/enroll", bytes.NewReader(enrollmentBody))
	enrollmentResponse := httptest.NewRecorder()
	rs.Enroll(enrollmentResponse, enrollment)
	if enrollmentResponse.Code != http.StatusOK {
		t.Fatalf("re-enroll status %d: %s", enrollmentResponse.Code, enrollmentResponse.Body.String())
	}
	if _, err = client.readFrame(); err == nil {
		t.Fatal("existing relay socket remained open after secret rotation")
	}
}

// TestRelayFutureAckDoesNotSkipEvents requires an exact ack, including on replay.
func TestRelayFutureAckDoesNotSkipEvents(t *testing.T) {
	// Serial: app.New changes the process-global outbound policy.
	t.Run("local", func(t *testing.T) { testRelayFutureAck(t, false) })
	t.Run("remote", func(t *testing.T) { testRelayFutureAck(t, true) })
}

func testRelayFutureAck(t *testing.T, remote bool) {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	st := testdb.OpenAt(t, dir)
	defer st.Close()
	cfg := config.Config{DataDir: dir, BaseURL: "http://example.test", Mode: "selfhosted", AllowPrivateOutbound: true, AppEncryptionKey: "01234567890123456789012345678901", MaxMessageBytes: 5 << 20, DefaultQuotaBytes: 50 << 20}
	hub := events.NewHub()
	svc, err := app.New(cfg, st, hub)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := st.CreateAccountAndAdmin(ctx, "A", "admin@example.com", "correct horse battery staple", 50<<20)
	d, _ := st.CreateDomain(ctx, u.AccountID, "example.com")
	box, _ := st.CreateInbox(ctx, u.AccountID, d.ID, "hermes", "Hermes")
	if remote {
		box, err = st.CreateStandaloneInbox(ctx, u.AccountID, store.StandaloneCreate{Address: "hermes@remote.example"})
		if err != nil {
			t.Fatal(err)
		}
	}
	rec := store.EnrollRecord{AccountID: u.AccountID, InboxID: box.ID, Name: "Hermes"}
	secret := "relay-secret-abcdefghijklmnopqrstuvwxyz"
	se, _ := cryptox.EncryptWithAAD(svc.EncryptionKey, []byte(secret), []byte(app.RelaySecretAAD("gateway-future-ack")))
	de, _ := cryptox.EncryptWithAAD(svc.EncryptionKey, []byte("delivery-secret"), []byte(app.RelaySecretAAD("gateway-future-ack")))
	conn, err := st.CreateHermesConnection(ctx, rec, "gateway-future-ack", se, de)
	if err != nil {
		t.Fatal(err)
	}
	var queued [2]model.Event
	for i := range queued {
		messageID := fmt.Sprintf("<future-%d@test>", i)
		if remote {
			arrival, _, aerr := st.RecordRemoteArrival(ctx, u.AccountID, box.ID, store.RemoteArrivalInput{FolderPath: "INBOX", UIDValidity: 1, UID: uint32(i + 1), RFCMessageID: messageID, FromAddress: "alice@outside.test", Subject: "Remote", SizeBytes: 4})
			if aerr != nil {
				t.Fatal(aerr)
			}
			queued[i], _, err = st.RecordRemoteArrivalEvent(ctx, u.AccountID, box.ID, arrival)
		} else {
			_, queued[i], _, err = st.CommitInbound(ctx, store.InboundRecord{Inbox: box, Provider: "mailgun", ProviderDeliveryID: messageID, RFCMessageID: messageID, From: model.Address{Address: "alice@outside.test"}, To: []string{box.Address}, EnvelopeTo: []string{box.Address}, Subject: "Future", Text: "body", RawPath: "messages/future.eml", SizeBytes: 4, ReceivedAt: time.Now().UTC()})
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	ev1, ev2 := queued[0], queued[1]
	rs := hermesrelay.New(svc)
	rs.SetAckTimeoutsForTest(300*time.Millisecond, time.Second)
	ts := httptest.NewServer(http.HandlerFunc(rs.ServeWebSocket))
	defer ts.Close()
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/relay"
	client := dialRawWS(t, wsURL, makeUpgradeTokenTest(conn.GatewayID, secret))
	defer client.close()
	if err = client.writeJSON(map[string]any{"type": "hello", "platform": "email", "botId": "default"}); err != nil {
		t.Fatal(err)
	}
	if _, err = client.readFrame(); err != nil {
		t.Fatal(err)
	}
	var inbound map[string]any
	if err = client.readJSON(&inbound); err != nil {
		t.Fatal(err)
	}
	if inbound["bufferId"] != ev1.Cursor {
		t.Fatalf("first event %#v", inbound)
	}
	// Ack a future buffer id (ev2) while ev1 is the event actually delivered.
	if err = client.writeJSON(map[string]any{"type": "inbound_ack", "bufferId": ev2.Cursor}); err != nil {
		t.Fatal(err)
	}
	// Without the exact ack, the connection must time out instead of advancing.
	if err = client.readJSON(&inbound); err == nil {
		t.Fatalf("future ack advanced delivery: %#v", inbound)
	}
	updated, err := st.GetHermesConnectionByGateway(ctx, conn.GatewayID)
	if err != nil || updated.LastAckEventID != conn.LastAckEventID {
		t.Fatalf("future ack persisted: %+v, %v", updated, err)
	}
	entries, err := st.ClientDeliveryLog(ctx, u.AccountID, conn.ID, 10, ev2.ID+1)
	if err != nil || len(entries) == 0 || entries[0].EventID != ev1.ID || entries[0].Status != "failed" {
		t.Fatalf("unacknowledged delivery log: %+v, %v", entries, err)
	}
	replay := dialRawWS(t, wsURL, makeUpgradeTokenTest(conn.GatewayID, secret))
	defer replay.close()
	if err = replay.writeJSON(map[string]any{"type": "hello", "platform": "email"}); err != nil {
		t.Fatal(err)
	}
	if _, err = replay.readFrame(); err != nil {
		t.Fatal(err)
	}
	if err = replay.readJSON(&inbound); err != nil || inbound["bufferId"] != ev1.Cursor {
		t.Fatalf("current event not replayed: %#v, %v", inbound, err)
	}
	// A future ack must not be cached and later stand in for ev2's real ack.
	if err = replay.writeJSON(map[string]any{"type": "inbound_ack", "bufferId": ev2.Cursor}); err != nil {
		t.Fatal(err)
	}
	if err = replay.writeJSON(map[string]any{"type": "inbound_ack", "bufferId": ev1.Cursor}); err != nil {
		t.Fatal(err)
	}
	if err = replay.readJSON(&inbound); err != nil || inbound["bufferId"] != ev2.Cursor {
		t.Fatalf("next event not delivered: %#v, %v", inbound, err)
	}
	if err = replay.readJSON(&inbound); err == nil {
		t.Fatalf("unacknowledged second event did not time out: %#v", inbound)
	}
	updated, err = st.GetHermesConnectionByGateway(ctx, conn.GatewayID)
	if err != nil || updated.LastAckEventID != ev1.ID {
		t.Fatalf("final cursor = %d, want %d; err=%v", updated.LastAckEventID, ev1.ID, err)
	}
}

// A disconnected relay must replay buffered events in order on reconnect.
func TestRelayDisconnectReconnectReplay(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st := testdb.OpenAt(t, dir)
	defer st.Close()
	cfg := config.Config{DataDir: dir, BaseURL: "http://example.test", Mode: "selfhosted", AllowPrivateOutbound: true, AppEncryptionKey: "01234567890123456789012345678901", MaxMessageBytes: 5 << 20, DefaultQuotaBytes: 50 << 20}
	hub := events.NewHub()
	svc, err := app.New(cfg, st, hub)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := st.CreateAccountAndAdmin(ctx, "A", "admin@example.com", "correct horse battery staple", 50<<20)
	d, _ := st.CreateDomain(ctx, u.AccountID, "example.com")
	box, _ := st.CreateInbox(ctx, u.AccountID, d.ID, "hermes", "Hermes")
	rec := store.EnrollRecord{AccountID: u.AccountID, InboxID: box.ID, Name: "Hermes"}
	secret := "relay-secret-abcdefghijklmnopqrstuvwxyz"
	se, _ := cryptox.EncryptWithAAD(svc.EncryptionKey, []byte(secret), []byte(app.RelaySecretAAD("gateway-replay")))
	de, _ := cryptox.EncryptWithAAD(svc.EncryptionKey, []byte("delivery-secret"), []byte(app.RelaySecretAAD("gateway-replay")))
	conn, err := st.CreateHermesConnection(ctx, rec, "gateway-replay", se, de)
	if err != nil {
		t.Fatal(err)
	}
	// Commit two events while disconnected.
	_, ev1, _, err := st.CommitInbound(ctx, store.InboundRecord{Inbox: box, Provider: "mailgun", ProviderDeliveryID: "replay-1", RFCMessageID: "<r1@test>", From: model.Address{Address: "alice@outside.test"}, To: []string{box.Address}, EnvelopeTo: []string{box.Address}, Subject: "Replay one", Text: "one", RawPath: "messages/r1.eml", SizeBytes: 4, ReceivedAt: time.Now().UTC()})
	if err != nil {
		t.Fatal(err)
	}
	_, ev2, _, err := st.CommitInbound(ctx, store.InboundRecord{Inbox: box, Provider: "mailgun", ProviderDeliveryID: "replay-2", RFCMessageID: "<r2@test>", From: model.Address{Address: "alice@outside.test"}, To: []string{box.Address}, EnvelopeTo: []string{box.Address}, Subject: "Replay two", Text: "two", RawPath: "messages/r2.eml", SizeBytes: 4, ReceivedAt: time.Now().UTC()})
	if err != nil {
		t.Fatal(err)
	}
	rs := hermesrelay.New(svc)
	ts := httptest.NewServer(http.HandlerFunc(rs.ServeWebSocket))
	defer ts.Close()
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/relay"
	client := dialRawWS(t, wsURL, makeUpgradeTokenTest(conn.GatewayID, secret))
	defer client.close()
	if err = client.writeJSON(map[string]any{"type": "hello", "platform": "email", "botId": "default"}); err != nil {
		t.Fatal(err)
	}
	if _, err = client.readFrame(); err != nil {
		t.Fatal(err)
	}
	// First event.
	var inbound map[string]any
	if err = client.readJSON(&inbound); err != nil {
		t.Fatal(err)
	}
	if inbound["bufferId"] != ev1.Cursor {
		t.Fatalf("first replay %#v", inbound)
	}
	if err = client.writeJSON(map[string]any{"type": "inbound_ack", "bufferId": ev1.Cursor}); err != nil {
		t.Fatal(err)
	}
	// Second event.
	if err = client.readJSON(&inbound); err != nil {
		t.Fatal(err)
	}
	if inbound["bufferId"] != ev2.Cursor {
		t.Fatalf("second replay %#v", inbound)
	}
	if err = client.writeJSON(map[string]any{"type": "inbound_ack", "bufferId": ev2.Cursor}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(30 * time.Millisecond)
	updated, err := st.GetHermesConnectionByGateway(ctx, conn.GatewayID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.LastAckEventID < ev2.ID {
		t.Fatalf("replay ack not persisted: %d", updated.LastAckEventID)
	}
}

// TestRelayOutboundUsesDefaultSender proves a relay send uses the inbox's
// configured default sender, including a managed alias on another domain,
// rather than always the primary address.
func TestRelayOutboundUsesDefaultSender(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st := testdb.OpenAt(t, dir)
	defer st.Close()
	cfg := config.Config{DataDir: dir, BaseURL: "http://example.test", Mode: "selfhosted", AllowPrivateOutbound: true, AppEncryptionKey: "01234567890123456789012345678901", MaxMessageBytes: 5 << 20, DefaultQuotaBytes: 50 << 20}
	hub := events.NewHub()
	svc, err := app.New(cfg, st, hub)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := st.CreateAccountAndAdmin(ctx, "A", "admin@example.com", "correct horse battery staple", 50<<20)
	d, _ := st.CreateDomain(ctx, u.AccountID, "example.com")
	box, _ := st.CreateInbox(ctx, u.AccountID, d.ID, "hermes", "Hermes")

	// The inbox default sender is a managed alias on a second domain.
	d2, _ := st.CreateDomain(ctx, u.AccountID, "other.com")
	if err := st.SetInboxAliases(ctx, model.Principal{AccountID: u.AccountID, Admin: true}, box.ID, []store.AliasInput{{DomainID: d2.ID, LocalPart: "agent", DisplayName: "Agent"}}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetInboxDefaultSender(ctx, u.AccountID, box.ID, "agent@other.com"); err != nil {
		t.Fatal(err)
	}

	rec := store.EnrollRecord{AccountID: u.AccountID, InboxID: box.ID, Name: "Hermes"}
	secret := "relay-secret-abcdefghijklmnopqrstuvwxyz"
	se, _ := cryptox.EncryptWithAAD(svc.EncryptionKey, []byte(secret), []byte(app.RelaySecretAAD("gateway-sender")))
	de, _ := cryptox.EncryptWithAAD(svc.EncryptionKey, []byte("delivery-secret"), []byte(app.RelaySecretAAD("gateway-sender")))
	conn, err := st.CreateHermesConnection(ctx, rec, "gateway-sender", se, de)
	if err != nil {
		t.Fatal(err)
	}
	thread, _, _, err := st.CommitInbound(ctx, store.InboundRecord{Inbox: box, Provider: "mailgun", ProviderDeliveryID: "sender-1", RFCMessageID: "<s1@test>", From: model.Address{Address: "alice@outside.test"}, To: []string{box.Address}, EnvelopeTo: []string{box.Address}, Subject: "Relay sender", Text: "hi", RawPath: "messages/s.eml", SizeBytes: 4, ReceivedAt: time.Now().UTC()})
	if err != nil {
		t.Fatal(err)
	}
	rs := hermesrelay.New(svc)
	ts := httptest.NewServer(http.HandlerFunc(rs.ServeWebSocket))
	defer ts.Close()
	client := dialRawWS(t, "ws"+strings.TrimPrefix(ts.URL, "http")+"/relay", makeUpgradeTokenTest(conn.GatewayID, secret))
	defer client.close()
	if err = client.writeJSON(map[string]any{"type": "hello", "platform": "email", "botId": "default"}); err != nil {
		t.Fatal(err)
	}
	if _, err = client.readFrame(); err != nil {
		t.Fatal(err)
	}
	// Drain the buffered inbound event so the socket is ready for the reply.
	var inbound map[string]any
	if err = client.readJSON(&inbound); err != nil {
		t.Fatal(err)
	}
	if err = client.writeJSON(map[string]any{"type": "inbound_ack", "bufferId": inbound["bufferId"]}); err != nil {
		t.Fatal(err)
	}
	if err = client.writeJSON(map[string]any{"type": "outbound", "requestId": "req-1", "action": map[string]any{"op": "send", "chat_id": thread.ThreadID, "content": "reply"}}); err != nil {
		t.Fatal(err)
	}
	var result map[string]any
	if err = client.readJSON(&result); err != nil {
		t.Fatal(err)
	}
	if result["type"] != "outbound_result" {
		t.Fatalf("outbound result %#v", result)
	}
	res, _ := result["result"].(map[string]any)
	if res == nil || res["success"] != true {
		t.Fatalf("outbound failed: %#v", result)
	}
	msgID, _ := res["message_id"].(string)
	sent, err := st.GetMessageByID(ctx, u.AccountID, msgID)
	if err != nil {
		t.Fatal(err)
	}
	if sent.From.Address != "agent@other.com" || sent.From.Name != "Agent" {
		t.Fatalf("relay did not use the default managed alias: %+v", sent.From)
	}
	// Demotion must apply to the socket that authenticated as Owner above.
	if err := st.SetHermesOutboundRole(ctx, u.AccountID, conn.ID, "assistant"); err != nil {
		t.Fatal(err)
	}
	if err := client.writeJSON(map[string]any{"type": "outbound", "requestId": "req-demoted", "action": map[string]any{"op": "send", "chat_id": thread.ThreadID, "content": "review this reply"}}); err != nil {
		t.Fatal(err)
	}
	result = nil
	if err := client.readJSON(&result); err != nil {
		t.Fatal(err)
	}
	res, _ = result["result"].(map[string]any)
	if res == nil || res["success"] != true {
		t.Fatalf("demoted reply failed: %#v", result)
	}
	draftID, _ := res["message_id"].(string)
	draft, err := st.GetDraftInternal(ctx, u.AccountID, draftID)
	if err != nil || draft.Status != model.DraftStatusPendingApproval {
		t.Fatalf("open demoted socket sent instead of requesting approval: %+v %v", draft, err)
	}
	if res["held_for_approval"] != true || res["draft_id"] != draftID {
		t.Fatalf("approval request not flagged as held: %#v", res)
	}

	// The allow list refuses an Owner reply without creating a pending draft.
	if err := st.SetHermesOutboundRole(ctx, u.AccountID, conn.ID, "owner"); err != nil {
		t.Fatal(err)
	}
	on, violation := true, model.RecipientViolationApprove
	if err := st.SetInboxRecipientPolicy(ctx, u.AccountID, box.ID, &[]string{}, &on, &violation); err != nil {
		t.Fatal(err)
	}
	if err := client.writeJSON(map[string]any{"type": "outbound", "requestId": "req-unlisted", "action": map[string]any{"op": "send", "chat_id": thread.ThreadID, "content": "off-list reply"}}); err != nil {
		t.Fatal(err)
	}
	result = nil
	if err := client.readJSON(&result); err != nil {
		t.Fatal(err)
	}
	res, _ = result["result"].(map[string]any)
	errorText, _ := res["error"].(string)
	if res == nil || res["success"] != false || res["held_for_approval"] != nil || !strings.Contains(errorText, "recipient not allowed") {
		t.Fatalf("off-list reply was not refused: %#v", result)
	}
}

// TestRelayOutboundBurstIsBounded proves a burst of outbound frames does not
// spawn unbounded work: every request receives exactly one result (success or a
// bounded "too many in-flight" rejection) and the socket stays healthy.
func TestRelayOutboundBurstIsBounded(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st := testdb.OpenAt(t, dir)
	defer st.Close()
	cfg := config.Config{DataDir: dir, BaseURL: "http://example.test", Mode: "selfhosted", AllowPrivateOutbound: true, AppEncryptionKey: "01234567890123456789012345678901", MaxMessageBytes: 5 << 20, DefaultQuotaBytes: 50 << 20, SendLimitPerMinute: 1 << 30}
	hub := events.NewHub()
	svc, err := app.New(cfg, st, hub)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := st.CreateAccountAndAdmin(ctx, "A", "admin@example.com", "correct horse battery staple", 50<<20)
	d, _ := st.CreateDomain(ctx, u.AccountID, "example.com")
	box, _ := st.CreateInbox(ctx, u.AccountID, d.ID, "hermes", "Hermes")
	rec := store.EnrollRecord{AccountID: u.AccountID, InboxID: box.ID, Name: "Hermes"}
	secret := "relay-secret-abcdefghijklmnopqrstuvwxyz"
	se, _ := cryptox.EncryptWithAAD(svc.EncryptionKey, []byte(secret), []byte(app.RelaySecretAAD("gateway-burst")))
	de, _ := cryptox.EncryptWithAAD(svc.EncryptionKey, []byte("delivery-secret"), []byte(app.RelaySecretAAD("gateway-burst")))
	conn, err := st.CreateHermesConnection(ctx, rec, "gateway-burst", se, de)
	if err != nil {
		t.Fatal(err)
	}
	thread, _, _, err := st.CommitInbound(ctx, store.InboundRecord{Inbox: box, Provider: "mailgun", ProviderDeliveryID: "burst-1", RFCMessageID: "<b1@test>", From: model.Address{Address: "alice@outside.test"}, To: []string{box.Address}, EnvelopeTo: []string{box.Address}, Subject: "Burst", Text: "hi", RawPath: "messages/b.eml", SizeBytes: 4, ReceivedAt: time.Now().UTC()})
	if err != nil {
		t.Fatal(err)
	}
	rs := hermesrelay.New(svc)
	ts := httptest.NewServer(http.HandlerFunc(rs.ServeWebSocket))
	defer ts.Close()
	client := dialRawWS(t, "ws"+strings.TrimPrefix(ts.URL, "http")+"/relay", makeUpgradeTokenTest(conn.GatewayID, secret))
	defer client.close()
	if err = client.writeJSON(map[string]any{"type": "hello", "platform": "email", "botId": "default"}); err != nil {
		t.Fatal(err)
	}
	if _, err = client.readFrame(); err != nil {
		t.Fatal(err)
	}
	var inbound map[string]any
	if err = client.readJSON(&inbound); err != nil {
		t.Fatal(err)
	}
	if err = client.writeJSON(map[string]any{"type": "inbound_ack", "bufferId": inbound["bufferId"]}); err != nil {
		t.Fatal(err)
	}
	const burst = 64
	for i := 0; i < burst; i++ {
		req := fmt.Sprintf("burst-%d", i)
		if err = client.writeJSON(map[string]any{"type": "outbound", "requestId": req, "action": map[string]any{"op": "send", "chat_id": thread.ThreadID, "content": "reply"}}); err != nil {
			t.Fatal(err)
		}
	}
	seen := map[string]int{}
	for len(seen) < burst {
		var result map[string]any
		if err = client.readJSON(&result); err != nil {
			t.Fatalf("after %d results: %v", len(seen), err)
		}
		if result["type"] != "outbound_result" {
			continue
		}
		rid, _ := result["requestId"].(string)
		if rid == "" {
			t.Fatalf("result without requestId: %#v", result)
		}
		seen[rid]++
	}
	for rid, n := range seen {
		if n != 1 {
			t.Fatalf("request %s received %d results, want 1", rid, n)
		}
	}
}

// A message.received event whose message was later deleted must be skipped
// rather than tearing the socket down, which would reconnect-loop forever on
// the same stale event.
func TestRelaySkipsDeletedMessageEvent(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st := testdb.OpenAt(t, dir)
	defer st.Close()
	cfg := config.Config{DataDir: dir, BaseURL: "http://example.test", Mode: "selfhosted", AllowPrivateOutbound: true, AppEncryptionKey: "01234567890123456789012345678901", MaxMessageBytes: 5 << 20, DefaultQuotaBytes: 50 << 20}
	hub := events.NewHub()
	svc, err := app.New(cfg, st, hub)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := st.CreateAccountAndAdmin(ctx, "A", "admin@example.com", "correct horse battery staple", 50<<20)
	d, _ := st.CreateDomain(ctx, u.AccountID, "example.com")
	box, _ := st.CreateInbox(ctx, u.AccountID, d.ID, "hermes", "Hermes")
	rec := store.EnrollRecord{AccountID: u.AccountID, InboxID: box.ID, Name: "Hermes"}
	secret := "relay-secret-abcdefghijklmnopqrstuvwxyz"
	se, _ := cryptox.EncryptWithAAD(svc.EncryptionKey, []byte(secret), []byte(app.RelaySecretAAD("gateway-test")))
	de, _ := cryptox.EncryptWithAAD(svc.EncryptionKey, []byte("delivery-secret"), []byte(app.RelaySecretAAD("gateway-test")))
	conn, err := st.CreateHermesConnection(ctx, rec, "gateway-test", se, de)
	if err != nil {
		t.Fatal(err)
	}
	gone, _, _, err := st.CommitInbound(ctx, store.InboundRecord{Inbox: box, Provider: "mailgun", ProviderDeliveryID: "relay-gone", RFCMessageID: "<gone@test>", From: model.Address{Address: "alice@outside.test"}, To: []string{box.Address}, EnvelopeTo: []string{box.Address}, Subject: "Deleted", Text: "gone", RawPath: "messages/g.eml", SizeBytes: 4, ReceivedAt: time.Now().UTC()})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err = st.DeleteMessage(ctx, model.Principal{AccountID: u.AccountID, Admin: true}, gone.ID); err != nil {
		t.Fatal(err)
	}
	_, ev, _, err := st.CommitInbound(ctx, store.InboundRecord{Inbox: box, Provider: "mailgun", ProviderDeliveryID: "relay-live", RFCMessageID: "<live@test>", From: model.Address{Address: "alice@outside.test"}, To: []string{box.Address}, EnvelopeTo: []string{box.Address}, Subject: "Live", Text: "live", RawPath: "messages/l.eml", SizeBytes: 4, ReceivedAt: time.Now().UTC()})
	if err != nil {
		t.Fatal(err)
	}
	rs := hermesrelay.New(svc)
	ts := httptest.NewServer(http.HandlerFunc(rs.ServeWebSocket))
	defer ts.Close()
	client := dialRawWS(t, "ws"+strings.TrimPrefix(ts.URL, "http")+"/relay", makeUpgradeTokenTest(conn.GatewayID, secret))
	defer client.close()
	if err = client.writeJSON(map[string]any{"type": "hello", "platform": "email", "botId": "default"}); err != nil {
		t.Fatal(err)
	}
	if _, err = client.readFrame(); err != nil {
		t.Fatal(err)
	}
	var inbound map[string]any
	if err = client.readJSON(&inbound); err != nil {
		t.Fatalf("connection dropped instead of skipping deleted message: %v", err)
	}
	if inbound["type"] != "inbound" || inbound["bufferId"] != ev.Cursor {
		t.Fatalf("expected live event %v, got %#v", ev.Cursor, inbound)
	}
	if err = client.writeJSON(map[string]any{"type": "inbound_ack", "bufferId": ev.Cursor}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(30 * time.Millisecond)
	updated, err := st.GetHermesConnectionByGateway(ctx, conn.GatewayID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.LastAckEventID < ev.ID {
		t.Fatalf("ack not persisted: %d", updated.LastAckEventID)
	}
}

// TestRelayDeliversRemoteArrival proves a detected remote arrival (a standalone
// inbox's new mail, which has no local message row) is delivered to the gateway as
// a remote-aware inbound event, and the durable cursor advances only on the
// gateway's acknowledgement.
func TestRelayDeliversRemoteArrival(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st := testdb.OpenAt(t, dir)
	defer st.Close()
	cfg := config.Config{DataDir: dir, BaseURL: "http://example.test", Mode: "selfhosted", AllowPrivateOutbound: true, AppEncryptionKey: "01234567890123456789012345678901", MaxMessageBytes: 5 << 20, DefaultQuotaBytes: 50 << 20}
	hub := events.NewHub()
	svc, err := app.New(cfg, st, hub)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := st.CreateAccountAndAdmin(ctx, "A", "admin@example.com", "correct horse battery staple", 50<<20)
	inbox, err := st.CreateStandaloneInbox(ctx, u.AccountID, store.StandaloneCreate{
		Address: "agent@remote.example",
		Remote:  &model.RemoteConnection{Host: "imap.remote.example", Username: "agent@remote.example"},
	})
	if err != nil {
		t.Fatal(err)
	}
	rec := store.EnrollRecord{AccountID: u.AccountID, InboxID: inbox.ID, Name: "Hermes"}
	secret := "relay-secret-abcdefghijklmnopqrstuvwxyz"
	se, _ := cryptox.EncryptWithAAD(svc.EncryptionKey, []byte(secret), []byte(app.RelaySecretAAD("gateway-remote")))
	de, _ := cryptox.EncryptWithAAD(svc.EncryptionKey, []byte("delivery-secret"), []byte(app.RelaySecretAAD("gateway-remote")))
	conn, err := st.CreateHermesConnection(ctx, rec, "gateway-remote", se, de)
	if err != nil {
		t.Fatal(err)
	}
	// A detected remote arrival: no local message row exists for it.
	arrival, _, err := st.RecordRemoteArrival(ctx, u.AccountID, inbox.ID, store.RemoteArrivalInput{
		FolderPath: "INBOX", UIDValidity: 7, UID: 42, RFCMessageID: "<remote@test>",
		FromName: "Alice", FromAddress: "alice@outside.test", Subject: "Remote mail",
	})
	if err != nil {
		t.Fatal(err)
	}
	ev, _, err := st.RecordRemoteArrivalEvent(ctx, u.AccountID, inbox.ID, arrival)
	if err != nil {
		t.Fatal(err)
	}
	rs := hermesrelay.New(svc)
	ts := httptest.NewServer(http.HandlerFunc(rs.ServeWebSocket))
	defer ts.Close()
	client := dialRawWS(t, "ws"+strings.TrimPrefix(ts.URL, "http")+"/relay", makeUpgradeTokenTest(conn.GatewayID, secret))
	defer client.close()
	if err = client.writeJSON(map[string]any{"type": "hello", "platform": "email", "botId": "default"}); err != nil {
		t.Fatal(err)
	}
	if _, err = client.readFrame(); err != nil {
		t.Fatal(err)
	}
	var inbound map[string]any
	if err = client.readJSON(&inbound); err != nil {
		t.Fatalf("remote arrival not delivered: %v", err)
	}
	if inbound["type"] != "inbound" || inbound["bufferId"] != ev.Cursor {
		t.Fatalf("inbound %#v", inbound)
	}
	e := inbound["event"].(map[string]any)
	if e["message_id"] != arrival.ID {
		t.Fatalf("event message_id = %v want %v", e["message_id"], arrival.ID)
	}
	meta := e["metadata"].(map[string]any)
	if meta["remote"] != true {
		t.Fatalf("event not remote-aware: %#v", meta)
	}
	if err = client.writeJSON(map[string]any{"type": "inbound_ack", "bufferId": ev.Cursor}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(30 * time.Millisecond)
	updated, err := st.GetHermesConnectionByGateway(ctx, conn.GatewayID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.LastAckEventID < ev.ID {
		t.Fatalf("ack not persisted: %d", updated.LastAckEventID)
	}
}
