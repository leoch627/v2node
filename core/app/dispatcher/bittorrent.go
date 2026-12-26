package dispatcher

import (
	"bytes"
	"encoding/binary"
	"errors"

	"github.com/xtls/xray-core/common/protocol/bittorrent"
)

// 内核只识别 BT 握手和 uTP 建连。这里补上找 peer 用的 DHT 和 tracker：
// 握手加密的 BT 识别不出来，但找不到 peer 就很难下载。
// 不匹配时直接返回错误（不返回 ErrNoClue），不会增加嗅探等待。

var errNotBTDiscovery = errors.New("not bittorrent peer discovery")

const udpTrackerMagic = 0x41727101980 // BEP 15 connect 请求的固定 protocol_id

// sniffBTUDP 识别 DHT（BEP 5）消息和 UDP tracker（BEP 15）的 connect 请求
func sniffBTUDP(b []byte) (SniffResult, error) {
	if len(b) >= 16 && binary.BigEndian.Uint64(b) == udpTrackerMagic && binary.BigEndian.Uint32(b[8:]) == 0 {
		return &bittorrent.SniffHeader{}, nil
	}
	if bytes.HasPrefix(b, []byte("d1:ad2:id20:")) || bytes.HasPrefix(b, []byte("d1:rd2:id20:")) ||
		// 带 BEP 42 ip 字段的响应
		(bytes.HasPrefix(b, []byte("d2:ip")) && bytes.Contains(b, []byte("1:rd2:id20:"))) {
		return &bittorrent.SniffHeader{}, nil
	}
	return nil, errNotBTDiscovery
}

// sniffBTTracker 识别 HTTP tracker 的 announce / scrape 请求
func sniffBTTracker(b []byte) (SniffResult, error) {
	if !bytes.HasPrefix(b, []byte("GET /")) {
		return nil, errNotBTDiscovery
	}
	line, _, _ := bytes.Cut(b[4:], []byte("\r\n"))
	path, query, _ := bytes.Cut(line, []byte("?"))
	name := path[bytes.LastIndexByte(path, '/')+1:]
	if !bytes.HasPrefix(name, []byte("announce")) && !bytes.HasPrefix(name, []byte("scrape")) {
		return nil, errNotBTDiscovery
	}
	if bytes.HasPrefix(query, []byte("info_hash=")) || bytes.Contains(query, []byte("&info_hash=")) {
		return &bittorrent.SniffHeader{}, nil
	}
	return nil, errNotBTDiscovery
}
