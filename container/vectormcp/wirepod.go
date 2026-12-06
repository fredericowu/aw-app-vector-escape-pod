package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// wp calls wire-pod's HTTP API on loopback. wire-pod's /api-sdk handlers answer HTTP 200 with a body
// starting "error:" on failure, so the body is parsed, not the status.
func (a *App) wp(ctx context.Context, method, path string, form url.Values, jsonBody any) ([]byte, error) {
	var body io.Reader
	ct := ""
	switch {
	case jsonBody != nil:
		b, err := json.Marshal(jsonBody)
		if err != nil {
			return nil, err
		}
		body, ct = bytes.NewReader(b), "application/json"
	case form != nil && method == http.MethodPost:
		body, ct = strings.NewReader(form.Encode()), "application/x-www-form-urlencoded"
	case form != nil:
		path += "?" + form.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(a.WirePod, "/")+path, body)
	if err != nil {
		return nil, err
	}
	if ct != "" {
		req.Header.Set("Content-Type", ct)
	}
	resp, err := a.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("wire-pod is not answering on %s: %v", a.WirePod, err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, err
	}
	s := strings.TrimSpace(string(b))
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("wire-pod %s: HTTP %d %s", path, resp.StatusCode, s)
	}
	if strings.HasPrefix(s, "error:") {
		return nil, fmt.Errorf("wire-pod %s: %s", path, strings.TrimSpace(strings.TrimPrefix(s, "error:")))
	}
	return b, nil
}

const closingConn = "client connection is closing"

func (a *App) connGen(esn string) int {
	a.recMu.Lock()
	defer a.recMu.Unlock()
	return a.recGen[esn]
}

// recoverConn drops wire-pod's cached connection for a robot, once per stale generation: a caller that saw the
// stale connection while another caller was already recovering it just retries on the fresh connection instead
// of disconnecting that one again.
func (a *App) recoverConn(ctx context.Context, esn string, seen int) {
	a.recMu.Lock()
	defer a.recMu.Unlock()
	if a.recGen[esn] != seen {
		return
	}
	a.wp(ctx, http.MethodPost, "/api-sdk/disconnect", url.Values{"serial": {esn}}, nil)
	a.recGen[esn]++
}

func (a *App) sdk(ctx context.Context, path string, args Args, kv ...string) ([]byte, error) {
	// wire-pod's Lookup only matches an explicit ESN, so resolve the default robot here.
	r, err := a.pick(args.Str("serial"))
	if err != nil {
		return nil, err
	}
	f := url.Values{"serial": {r.Esn}}
	for i := 0; i+1 < len(kv); i += 2 {
		f.Set(kv[i], kv[i+1])
	}
	for attempt := 0; ; attempt++ {
		gen := a.connGen(r.Esn)
		b, err := a.wp(ctx, http.MethodPost, "/api-sdk/"+path, f, nil)
		// wire-pod caches its robot connection. When the robot's recorded address changes (a pod
		// recreation behind NAT) the cached connection is closed under it and every RPC answers
		// "rpc error: ... client connection is closing", sometimes as a bare body without the
		// "error:" prefix. Dropping the cached connection makes wire-pod redial; retry once.
		// Only that exact error is retried: a deadline or other RPC error may mean the robot already
		// applied a write, so it must never be replayed.
		stale := (err != nil && strings.Contains(err.Error(), closingConn)) ||
			(err == nil && strings.Contains(string(b), closingConn) && strings.HasPrefix(strings.TrimSpace(string(b)), "rpc error"))
		if !stale {
			return b, err
		}
		if attempt == 0 {
			a.recoverConn(ctx, r.Esn, gen)
			continue
		}
		if err == nil {
			err = fmt.Errorf("wire-pod %s: %s", path, strings.TrimSpace(string(b)))
		}
		return nil, err
	}
}

// settingsJdoc pulls the robot's settings through wire-pod. The handler also refreshes wire-pod's cached
// vic.RobotSettings jdoc; wire-pod is the jdocs server in escape pod mode, so every settings write must be
// followed by this call or the stale cache can revert it.
func (a *App) settingsJdoc(ctx context.Context, args Args) (map[string]any, error) {
	b, err := a.sdk(ctx, "get_sdk_settings", args)
	if err != nil {
		return nil, err
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("settings jdoc is not JSON: %s", strings.TrimSpace(string(b)))
	}
	return m, nil
}

// writeSettings changes robot settings and then resyncs wire-pod's jdoc cache, returning the fresh jdoc.
//
// The write goes straight to the robot's own /v1/update_settings (what wire-pod itself calls). wire-pod builds
// that HTTPS client without proxy support, so behind a VM or bridge it dials the recorded NAT address, which is
// the pod itself, and the write never reaches the robot. The resync still goes through wire-pod (gRPC, which
// robotproxy does redirect): wire-pod is the jdocs server in escape pod mode, and a write that skips this can be
// reverted by a stale cache.
func (a *App) writeSettings(ctx context.Context, args Args, settings map[string]any) (map[string]any, error) {
	r, err := a.pick(args.Str("serial"))
	if err != nil {
		return nil, err
	}
	if err := a.updateSettings(ctx, r, settings); err != nil {
		return nil, err
	}
	jd, err := a.settingsJdoc(ctx, Args{"serial": r.Esn}) // the robot that was written, not "the default" again
	if err != nil {
		return nil, fmt.Errorf("settings were written but the wire-pod resync failed: %v", err)
	}
	return jd, nil
}
