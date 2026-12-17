package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type eventDelivery struct {
	Mode   string `json:"mode"`
	URL    string `json:"url"`
	Secret string `json:"secret"`
}

func (d eventDelivery) valid(host string) bool {
	u, err := url.Parse(d.URL)
	if err != nil || u.Scheme != "https" || u.Host != host || u.User != nil || u.Fragment != "" || d.Mode != "webhook" || !strings.HasPrefix(d.Secret, "whsec_") {
		return false
	}
	key, err := base64.StdEncoding.DecodeString(d.Secret[6:])
	return err == nil && len(key) >= 24 && len(key) <= 64
}

// Dial the validated address directly. TLS still verifies the original DNS name.
func publicCallbackIP(a netip.Addr) bool {
	a = a.Unmap()
	if !a.IsGlobalUnicast() || a.IsPrivate() || a.IsLoopback() || a.IsLinkLocalUnicast() {
		return false
	}
	if a.Is6() && !netip.MustParsePrefix("2000::/3").Contains(a) {
		return false
	}
	for _, s := range []string{"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4", "2001::/23", "2001:db8::/32", "2002::/16", "3fff::/20"} {
		if netip.MustParsePrefix(s).Contains(a) {
			return false
		}
	}
	return true
}

func webhookClient() *http.Client {
	return &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil || port != "443" {
				return nil, errors.New("invalid webhook port")
			}
			ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
			if err != nil {
				return nil, err
			}
			for _, ip := range ips {
				if !publicCallbackIP(ip) {
					continue
				}
				c, e := (&net.Dialer{Timeout: 3 * time.Second}).DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
				if e == nil {
					return c, nil
				}
			}
			return nil, errors.New("no reachable public callback address")
		}}}
}

func (h *eventHub) post(ctx context.Context, s subscription, id string, payload any, challenge string) bool {
	if !s.Delivery.valid(h.host) {
		return false
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return false
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.Delivery.URL, bytes.NewReader(body))
	if err != nil {
		return false
	}
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	key, _ := base64.StdEncoding.DecodeString(s.Delivery.Secret[6:])
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(id + "." + ts + "."))
	mac.Write(body)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("webhook-id", id)
	req.Header.Set("webhook-timestamp", ts)
	req.Header.Set("webhook-signature", "v1,"+base64.StdEncoding.EncodeToString(mac.Sum(nil)))
	req.Header.Set("X-MCP-Subscription-Id", s.ID)
	resp, err := h.client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return false
	}
	if challenge == "" {
		return true
	}
	var answer struct{ Challenge string }
	return json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&answer) == nil && hmac.Equal([]byte(answer.Challenge), []byte(challenge))
}

func (h *eventHub) verify(s subscription) bool {
	challenge := rand.Text()
	return h.post(context.Background(), s, "verify_"+rand.Text(), map[string]string{"type": "verification", "challenge": challenge}, challenge)
}
