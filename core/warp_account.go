package core

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"
)

var (
	warpRegisterURL = "https://api.cloudflareclient.com/v0a1922/reg"
	warpTraceURL    = "https://www.cloudflare.com/cdn-cgi/trace"
)

// warpAccount 是本机注册的 WARP 设备，保存在 warpAccountPath。
// 每台机器各用一个，多台共用同一个密钥会互相挤掉线。
type warpAccount struct {
	PrivateKey    string    `json:"private_key"`
	PeerPublicKey string    `json:"peer_public_key"`
	Endpoint      string    `json:"endpoint"`
	Addresses     []string  `json:"addresses"`
	Reserved      []int     `json:"reserved"`
	CreatedAt     time.Time `json:"created_at"`
}

func (a *warpAccount) valid() bool {
	return a.PrivateKey != "" && a.PeerPublicKey != "" && a.Endpoint != "" &&
		len(a.Addresses) > 0 && (len(a.Reserved) == 0 || len(a.Reserved) == 3)
}

func loadWarpAccount(path string) (*warpAccount, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	account := &warpAccount{}
	if err := json.Unmarshal(data, account); err != nil {
		return nil, err
	}
	if !account.valid() {
		return nil, errors.New("incomplete WARP account")
	}
	return account, nil
}

func saveWarpAccount(path string, account *warpAccount) error {
	data, err := json.MarshalIndent(account, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func registerWarp(ctx context.Context) (*warpAccount, error) {
	key, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	body, err := json.Marshal(map[string]string{
		"key":        base64.StdEncoding.EncodeToString(key.PublicKey().Bytes()),
		"install_id": "",
		"fcm_token":  "",
		"tos":        now.Format("2006-01-02T15:04:05.000Z"),
		"model":      "PC",
		"type":       "Android",
		"locale":     "en_US",
	})
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, warpRegisterURL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json; charset=UTF-8")
	req.Header.Set("User-Agent", "okhttp/3.12.1")
	req.Header.Set("CF-Client-Version", "a-6.3-1922")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("register returned %s", resp.Status)
	}
	account, err := parseWarpRegistration(data)
	if err != nil {
		return nil, err
	}
	account.PrivateKey = base64.StdEncoding.EncodeToString(key.Bytes())
	account.CreatedAt = now
	return account, nil
}

func parseWarpRegistration(data []byte) (*warpAccount, error) {
	var r struct {
		Config struct {
			ClientID  string `json:"client_id"`
			Interface struct {
				Addresses struct {
					V4 string `json:"v4"`
					V6 string `json:"v6"`
				} `json:"addresses"`
			} `json:"interface"`
			Peers []struct {
				PublicKey string `json:"public_key"`
				Endpoint  struct {
					Host string `json:"host"`
				} `json:"endpoint"`
			} `json:"peers"`
		} `json:"config"`
	}
	if err := json.Unmarshal(data, &r); err != nil {
		return nil, err
	}
	if len(r.Config.Peers) == 0 || r.Config.Peers[0].PublicKey == "" {
		return nil, errors.New("register response has no peer")
	}
	account := &warpAccount{
		PeerPublicKey: r.Config.Peers[0].PublicKey,
		Endpoint:      "engage.cloudflareclient.com",
	}
	if host, _, err := net.SplitHostPort(r.Config.Peers[0].Endpoint.Host); err == nil && host != "" {
		account.Endpoint = host
	}
	for _, address := range []string{r.Config.Interface.Addresses.V4, r.Config.Interface.Addresses.V6} {
		if address != "" {
			account.Addresses = append(account.Addresses, address)
		}
	}
	if len(account.Addresses) == 0 {
		return nil, errors.New("register response has no address")
	}
	if id, err := base64.StdEncoding.DecodeString(r.Config.ClientID); err == nil && len(id) == 3 {
		account.Reserved = []int{int(id[0]), int(id[1]), int(id[2])}
	}
	return account, nil
}

// inMainlandChina 判断本机出口是否在中国大陆
func inMainlandChina(ctx context.Context) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, warpTraceURL, nil)
	if err != nil {
		return false, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	scanner := bufio.NewScanner(io.LimitReader(resp.Body, 64*1024))
	for scanner.Scan() {
		if loc, ok := strings.CutPrefix(scanner.Text(), "loc="); ok {
			return loc == "CN", nil
		}
	}
	return false, errors.New("trace response has no location")
}
