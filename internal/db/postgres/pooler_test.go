//go:build integration

package postgres

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net"
	"net/url"
	"testing"
)

// refusal is pgbouncer's answer to a startup message naming a parameter it
// does not know: FATAL, SQLSTATE 08P01.
var refusal = func() []byte {
	body := []byte("SFATAL\x00VFATAL\x00C08P01\x00Munsupported startup parameter: default_transaction_read_only\x00\x00")
	b := bytes.NewBuffer([]byte{'E'})
	_ = binary.Write(b, binary.BigEndian, int32(len(body)+4))
	b.Write(body)
	return b.Bytes()
}()

// pooler stands in for pgbouncer: it forwards to target, refusing a startup
// message that names default_transaction_read_only.
func pooler(t *testing.T, target string) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				msg, err := startup(c)
				if err != nil {
					return
				}
				if bytes.Contains(msg, []byte("default_transaction_read_only")) {
					_, _ = c.Write(refusal)
					return
				}
				up, err := net.Dial("tcp", target)
				if err != nil {
					return
				}
				defer up.Close()
				if _, err := up.Write(msg); err != nil {
					return
				}
				go func() { _, _ = io.Copy(up, c) }()
				_, _ = io.Copy(c, up)
			}()
		}
	}()
	return ln.Addr().String()
}

// startup is the startup message read whole, the way it came: its length
// first, which goes back to the server as it is.
func startup(c net.Conn) ([]byte, error) {
	var n int32
	if err := binary.Read(c, binary.BigEndian, &n); err != nil {
		return nil, err
	}
	msg := make([]byte, n)
	binary.BigEndian.PutUint32(msg, uint32(n))
	_, err := io.ReadFull(c, msg[4:])
	return msg, err
}

// A pooler that refuses the read-only startup parameter is no dead end:
// Connect dials again without it, and sets nothing in its place (§8.2): a
// session-level SET stays on the backend, which a transaction-mode pooler
// hands to the next client, whose writes would fail with 25006. Info.Pooled
// tells the app.
func TestConnectThroughPooler(t *testing.T) {
	u, err := url.Parse(IntegrationDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	u.Host = pooler(t, u.Host)
	q := u.Query()
	q.Set("sslmode", "disable")
	u.RawQuery = q.Encode()
	c, info, err := Connect(context.Background(), u.String(), "", true)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if !info.Pooled {
		t.Fatal("Info.Pooled is false behind a pooler that refused the parameter")
	}
	ctx := context.Background()
	if r, err := c.Query(ctx, "show default_transaction_read_only"); err != nil || r.Rows[0][0].S != "off" {
		t.Fatalf("a session-level read-only was left on the backend: %v %v", r.Rows, err)
	}
}

// A direct server takes the parameter: read-only, and not Pooled.
func TestConnectDirectIsNotPooled(t *testing.T) {
	c, info, err := Connect(context.Background(), IntegrationDSN(t), "", true)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if info.Pooled {
		t.Fatal("Info.Pooled is true on a direct connection")
	}
	if r, err := c.Query(context.Background(), "show default_transaction_read_only"); err != nil || r.Rows[0][0].S != "on" {
		t.Fatalf("read only: %v %v", r.Rows, err)
	}
}
