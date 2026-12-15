package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/coder/websocket"
)

func TestPickTunnelService(t *testing.T) {
	svcs := []struct{ Kind, Name string }{
		{Kind: "DATABASE", Name: "db"},
		{Kind: "CACHE", Name: "cache"},
		{Kind: "STORAGE", Name: "media"},
	}
	got, err := pickTunnelService("acme/shop/api/staging", svcs, "")
	if err != nil || got != "db" {
		t.Fatalf("single database default = %q, %v", got, err)
	}
	got, err = pickTunnelService("acme/shop/api/staging", svcs, "cache")
	if err != nil || got != "cache" {
		t.Fatalf("explicit cache = %q, %v", got, err)
	}
	if _, err := pickTunnelService("acme/shop/api/staging", svcs, "media"); err == nil || !strings.Contains(err.Error(), "no tunnelable service media") {
		t.Fatalf("storage should be refused: %v", err)
	}

	twoDBs := []struct{ Kind, Name string }{
		{Kind: "DATABASE", Name: "db"},
		{Kind: "DATABASE", Name: "analytics"},
	}
	if _, err := pickTunnelService("acme/shop/api/staging", twoDBs, ""); err == nil || !strings.Contains(err.Error(), "Name one") {
		t.Fatalf("multiple databases without arg: %v", err)
	}

	onlyCache := []struct{ Kind, Name string }{{Kind: "CACHE", Name: "cache"}}
	got, err = pickTunnelService("acme/shop/web/staging", onlyCache, "")
	if err != nil || got != "cache" {
		t.Fatalf("single non-db service = %q, %v", got, err)
	}
}

func TestTunnelURLAndOutput(t *testing.T) {
	pg := tunnelAttach{
		Service: "db", Engine: "postgres", Port: 5432,
		Database: "app", Username: "app", Password: "p@ss/word",
	}
	if got := tunnelURL(pg, 15432); got != "postgres://app:p%40ss%2Fword@127.0.0.1:15432/app" {
		t.Fatalf("postgres url = %q", got)
	}
	var buf bytes.Buffer
	if err := printTunnelInfo(&buf, "acme/shop/api/staging", pg, 15432, false); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	for _, want := range []string{"127.0.0.1:15432", "Database:  app", "psql \"postgres://app:p%40ss%2Fword@127.0.0.1:15432/app\""} {
		if !strings.Contains(out, want) {
			t.Errorf("text output missing %q:\n%s", want, out)
		}
	}

	buf.Reset()
	if err := printTunnelInfo(&buf, "acme/shop/api/staging", pg, 15432, true); err != nil {
		t.Fatal(err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(buf.Bytes(), &parsed); err != nil {
		t.Fatalf("json output invalid: %v\n%s", err, buf.String())
	}
	if parsed["host"] != "127.0.0.1" || parsed["port"] != float64(15432) || parsed["engine"] != "postgres" {
		t.Fatalf("json output = %#v", parsed)
	}

	redis := tunnelAttach{Service: "cache", Engine: "valkey", Port: 6379}
	if got := tunnelURL(redis, 6379); got != "redis://127.0.0.1:6379" {
		t.Fatalf("valkey url = %q", got)
	}
	if got := tunnelClientCommand(redis, 6379, "redis://127.0.0.1:6379"); got != "redis-cli -h 127.0.0.1 -p 6379" {
		t.Fatalf("valkey command = %q", got)
	}
}

func TestBridgeTunnelPipesTCPBidirectionally(t *testing.T) {
	echoWS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("ticket") != "tok-1" {
			http.Error(w, "bad ticket", http.StatusForbidden)
			return
		}
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer ws.CloseNow()
		conn := websocket.NetConn(r.Context(), ws, websocket.MessageBinary)
		defer conn.Close()
		_, _ = io.Copy(conn, conn)
	}))
	defer echoWS.Close()

	wsURL := "ws" + strings.TrimPrefix(echoWS.URL, "http")
	clientSide, bridgeSide := net.Pipe()
	defer clientSide.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- bridgeTunnel(ctx, bridgeSide, wsURL, "tok-1")
	}()

	msg := []byte("SELECT 1;\n")
	if _, err := clientSide.Write(msg); err != nil {
		t.Fatal(err)
	}
	reply := make([]byte, len(msg))
	if _, err := io.ReadFull(clientSide, reply); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(reply, msg) {
		t.Fatalf("echoed %q, want %q", reply, msg)
	}
	_ = clientSide.Close()
	if err := <-done; err != nil {
		t.Fatalf("bridgeTunnel returned %v", err)
	}
}
