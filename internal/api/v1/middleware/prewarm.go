// Copyright (c) 2026 Stellar Index contributors.
// SPDX-License-Identifier: Apache-2.0

package middleware

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"net"
	"net/http"
)

// HeaderPrewarmToken carries this process's prewarm token on the API's own loopback warm requests.
const HeaderPrewarmToken = "X-Stellarindex-Prewarm"

// prewarmToken is minted once per process and never leaves it except on loopback requests to itself; nothing logs request headers.
var prewarmToken = func() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b) // crypto/rand.Read never returns an error
	return hex.EncodeToString(b)
}()

// PrewarmToken is the token the API's own warm client sends in [HeaderPrewarmToken]. Never log it.
func PrewarmToken() string { return prewarmToken }

// ProxyForwardHeaders are the headers a reverse proxy adds for a remote client. Their PRESENCE is the signal, not their value; a
// direct local request sets none.
var ProxyForwardHeaders = []string{
	"X-Forwarded-For",
	"X-Forwarded-Host",
	"X-Real-Ip",
	"Forwarded",
}

// IsSelfPrewarm reports a request from this process's own warm client: a loopback peer, no proxy forwarding header, and this
// process's token, compared in constant time. A User-Agent alone never qualifies.
func IsSelfPrewarm(r *http.Request) bool {
	got := r.Header.Get(HeaderPrewarmToken)
	if got == "" || subtle.ConstantTimeCompare([]byte(got), []byte(prewarmToken)) != 1 {
		return false
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return false
	}
	for _, h := range ProxyForwardHeaders {
		if len(r.Header.Values(h)) > 0 {
			return false
		}
	}
	return true
}
