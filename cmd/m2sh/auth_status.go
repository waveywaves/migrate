package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"
)

func authDocument(ctx context.Context, endpoint string) ([]byte, error) {
	client := http.Client{
		Timeout:       10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", res.StatusCode)
	}
	return io.ReadAll(io.LimitReader(res.Body, 64<<10))
}

func (o authOptions) report(ctx context.Context, site string, current, desired map[string]string) error {
	var failed bool
	check := func(name string, ok bool) {
		if ok {
			fmt.Println(name + ": OK")
		} else {
			fmt.Println(name + ": missing or mismatched")
			failed = true
		}
	}
	check("Frontend SITE_URL", browserOrigin(current["SITE_URL"]) &&
		(o.frontend == "" || current["SITE_URL"] == o.frontend))
	check("Google OAuth credentials", current["AUTH_GOOGLE_ID"] != "" && current["AUTH_GOOGLE_SECRET"] != "" &&
		(o.googleSecret == "" || (current["AUTH_GOOGLE_ID"] == desired["AUTH_GOOGLE_ID"] &&
			current["AUTH_GOOGLE_SECRET"] == desired["AUTH_GOOGLE_SECRET"])))
	if o.googleSecret == "" {
		fmt.Println("Google callback: unverified (supply --google-secret to compare client JSON)")
	}
	if current["RESEND_API_KEY"] == "" {
		fmt.Println("Email OTP: Resend not configured (optional)")
	} else {
		fmt.Println("Email OTP: Resend configured, delivery not tested")
	}
	var discovery struct {
		Issuer string `json:"issuer"`
		JWKS   string `json:"jwks_uri"`
	}
	raw, err := authDocument(ctx, site+"/.well-known/openid-configuration")
	check("Convex Auth issuer", err == nil && json.Unmarshal(raw, &discovery) == nil &&
		discovery.Issuer == site && discovery.JWKS == site+"/.well-known/jwks.json")
	pub, keyErr := signingPublic(current["JWT_PRIVATE_KEY"], current["JWKS"])
	keys, err := authDocument(ctx, site+"/.well-known/jwks.json")
	check("Published signing key", keyErr == nil && err == nil && matchesJWKS(pub, string(keys)))
	if o.session {
		check("Signed, unexpired destination session", keyErr == nil && validSession(os.Getenv("M2SH_SESSION_JWT"), site, pub))
	} else {
		fmt.Println("Session: unverified (use --verify-session after browser sign-in)")
	}
	fmt.Println("Cutover: not verified by auth checks; test browser login, account mapping and tenant access separately")
	if failed {
		return errors.New("stage authentication checks failed")
	}
	return nil
}
