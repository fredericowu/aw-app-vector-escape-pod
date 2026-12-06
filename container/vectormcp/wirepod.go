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
		b, err := a.wp(ctx, http.MethodPost, "/api-sdk/"+path, f, nil)
		// wire-pod caches its robot connection. When the robot's recorded address changes (a pod
		// recreation behind NAT) the cached connection is closed under it and every RPC answers
		// "rpc error: ... client connection is closing", sometimes as a bare body without the
		// "error:" prefix. Dropping the cached connection makes wire-pod redial; retry once.
		stale := (err != nil && strings.Contains(err.Error(), "rpc error")) ||
			(err == nil && strings.HasPrefix(strings.TrimSpace(string(b)), "rpc error"))
		if !stale {
			return b, err
		}
		if attempt == 0 {
			a.wp(ctx, http.MethodPost, "/api-sdk/disconnect", url.Values{"serial": {r.Esn}}, nil)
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

// writeSetting performs one wire-pod settings write and the mandatory resync, returning the fresh jdoc.
func (a *App) writeSetting(ctx context.Context, args Args, path string, kv ...string) (map[string]any, error) {
	if _, err := a.sdk(ctx, path, args, kv...); err != nil {
		return nil, err
	}
	return a.settingsJdoc(ctx, args)
}
