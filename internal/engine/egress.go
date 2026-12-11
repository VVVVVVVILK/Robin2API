package engine

import (
	"net/http"
	"strings"

	"github.com/vilk/robin2api/internal/media"
	"github.com/vilk/robin2api/internal/oauth"
	"github.com/vilk/robin2api/internal/proxy"
	"github.com/vilk/robin2api/internal/store"
)

// AccountProxyInvalidCode is the error code returned when an account's proxy URL cannot be used.
const AccountProxyInvalidCode = "ROBIN_ACCOUNT_PROXY_INVALID"

// egress is the outbound HTTP path used for one account.
type egress struct {
	client   *http.Client
	rpc      *oauth.RobinRPCClient
	uploader *media.Uploader
}

// egressFor returns the outbound path for acc. An account with its own proxy address gets a path through that
// proxy; every other account uses the engine-wide path (global proxy setting or a direct connection).
// The engine-wide path is read from the Engine fields on each call so overrides made after New stay effective.
func (e *Engine) egressFor(acc *store.AccountRecord) (*egress, error) {
	if strings.TrimSpace(acc.Proxy) == "" {
		return &egress{client: e.HTTPClient, rpc: e.RPC, uploader: e.Uploader}, nil
	}
	return e.egressThrough(acc.Proxy)
}

// EgressFor returns the HTTP client and RPC client that leave through proxyURL (empty = the engine-wide path).
// The admin console uses it for steps that belong to one account, such as the OAuth exchange or a quota probe.
func (e *Engine) EgressFor(proxyURL string) (*http.Client, *oauth.RobinRPCClient, error) {
	if strings.TrimSpace(proxyURL) == "" {
		return e.HTTPClient, e.RPC, nil
	}
	eg, err := e.egressThrough(proxyURL)
	if err != nil {
		return nil, nil, err
	}
	return eg.client, eg.rpc, nil
}

// egressThrough returns the cached path for one normalized proxy URL, creating it on first use.
func (e *Engine) egressThrough(raw string) (*egress, error) {
	norm, err := proxy.NormalizeURL(raw)
	if err != nil {
		// The URL is not echoed here: it can carry a password.
		return nil, &TurnError{Code: AccountProxyInvalidCode, Status: 500, Message: "this account's proxy address is invalid; fix it in the account settings"}
	}
	e.egressMu.Lock()
	defer e.egressMu.Unlock()
	if eg, ok := e.egressCache[norm]; ok {
		return eg, nil
	}
	d := proxy.NewDialer(norm)
	client := d.NewHTTPClient(0, nil) // timeouts are controlled per request by its context
	rpc := *e.RPC                     // copy keeps test overrides such as Origin, and only swaps the client
	rpc.HTTPClient = client
	up := *e.Uploader // the blob cache stays shared across accounts
	up.Client = client
	if e.egressCache == nil {
		e.egressCache = make(map[string]*egress)
	}
	eg := &egress{client: client, rpc: &rpc, uploader: &up}
	e.egressCache[norm] = eg
	e.egressDialers = append(e.egressDialers, d)
	return eg, nil
}

func (e *Engine) closeEgresses() {
	e.egressMu.Lock()
	dialers := append([]*proxy.Dialer(nil), e.egressDialers...)
	e.egressDialers = nil
	e.egressCache = nil
	e.egressMu.Unlock()
	for _, d := range dialers {
		d.CloseAll()
	}
}
