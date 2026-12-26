package dispatcher

import (
	"context"
	"encoding/hex"
	"testing"

	"github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/core"
)

func TestSniffBitTorrent(t *testing.T) {
	id := "abcdefghij0123456789"
	unhex := func(s string) string {
		b, err := hex.DecodeString(s)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	for _, c := range []struct {
		name    string
		network net.Network
		payload string
		want    string
	}{
		{"handshake", net.Network_TCP, "\x13BitTorrent protocol" + "\x00\x00\x00\x00\x00\x10\x00\x05" + id + id, "bittorrent"},
		{"http tracker", net.Network_TCP, "GET /announce?info_hash=%12%34&port=6881 HTTP/1.1\r\nHost: t.test\r\n\r\n", "bittorrent"},
		{"http tracker passkey", net.Network_TCP, "GET /x/announce.php?passkey=1&info_hash=%12 HTTP/1.1\r\nHost: t.test\r\n\r\n", "bittorrent"},
		{"http scrape", net.Network_TCP, "GET /scrape?info_hash=%12 HTTP/1.1\r\nHost: t.test\r\n\r\n", "bittorrent"},
		{"web page", net.Network_TCP, "GET /announcements?id=1 HTTP/1.1\r\nHost: t.test\r\n\r\n", "http1"},
		{"torrent site search", net.Network_TCP, "GET /search?info_hash=abc HTTP/1.1\r\nHost: t.test\r\n\r\n", "http1"},
		{"utp syn", net.Network_UDP, unhex("4100" + "1234" + "00000001" + "00000000" + "00100000" + "0001" + "0000"), "bittorrent"},
		{"dht query", net.Network_UDP, "d1:ad2:id20:" + id + "e1:q4:ping1:t2:aa1:y1:qe", "bittorrent"},
		{"dht response", net.Network_UDP, "d1:rd2:id20:" + id + "e1:t2:aa1:y1:re", "bittorrent"},
		{"dht response with ip", net.Network_UDP, "d2:ip6:\x01\x02\x03\x04\x1a\xe11:rd2:id20:" + id + "e1:t2:aa1:y1:re", "bittorrent"},
		{"udp tracker", net.Network_UDP, unhex("0000041727101980" + "00000000" + "12345678"), "bittorrent"},
		{"dns", net.Network_UDP, unhex("123401000001000000000000" + "076578616d706c6503636f6d0000010001"), ""},
		{"stun", net.Network_UDP, unhex("000100002112a442" + "000102030405060708090a0b"), ""},
		{"wireguard", net.Network_UDP, unhex("01000000" + "0102030405060708090a0b0c0d0e0f10111213141516"), ""},
		{"other bencode", net.Network_UDP, "d3:foo3:bare0123456789abcdef", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.WithValue(context.Background(), core.XrayKey(1), &core.Instance{})
			got := ""
			if r, err := NewSniffer(ctx).Sniff(ctx, []byte(c.payload), c.network); err == nil {
				got = r.Protocol()
			}
			if got != c.want {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}
}
