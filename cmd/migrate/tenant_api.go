package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"
)

type tenantEndpoint struct{ origin, key, peer, tenant string }

var tenantClient = http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func (e tenantEndpoint) call(ctx context.Context, fn string, args map[string]any, out any) error {
	if args == nil {
		args = map[string]any{}
	}
	args["tenant"], args["peer"] = e.tenant, e.peer
	body, err := json.Marshal(map[string]any{"path": "tenantMove:" + fn, "args": args, "format": "convex_encoded_json"})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", e.origin+"/api/function", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Convex "+e.key)
	req.Header.Set("Content-Type", "application/json")
	res, err := tenantClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	var reply struct {
		Status           string
		Value, ErrorData json.RawMessage
	}
	decodeErr := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&reply)
	if decodeErr != nil || res.StatusCode != 200 || reply.Status != "success" {
		// Recognize only fixed operator-safe codes, never backend error text.
		if string(reply.ErrorData) == `"SHARED_DEPENDENCY_MISMATCH"` {
			return fmt.Errorf("%s: tenantMove:%s refused: shared dependency differs", e.origin, fn)
		}
		return fmt.Errorf("%s: tenantMove:%s refused (HTTP %d); check adapter, peer, bounds and phase", e.origin, fn, res.StatusCode)
	}
	if out != nil {
		return json.Unmarshal(reply.Value, out)
	}
	return nil
}
