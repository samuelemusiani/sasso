package internal

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"samuelemusiani/sasso/internal/auth"
)

func FetchNets(parentCtx context.Context, endpoint, secret string) ([]Net, error) {
	return fetch[[]Net](parentCtx, endpoint+"/internal/net", secret, "nets")
}

func FetchPortForwards(parentCtx context.Context, endpoint, secret string) ([]PortForward, error) {
	return fetch[[]PortForward](parentCtx, endpoint+"/internal/port-forwards", secret, "port forwards")
}

func FetchWireguard(parentCtx context.Context, endpoint, secret string) (*Wireguard, error) {
	return fetch[*Wireguard](parentCtx, endpoint+"/internal/vpn/wireguard", secret, "vpn status")
}

// fetch performs an authenticated GET of url and decodes the JSON body into a
// T. what names the resource in the errors.
func fetch[T any](parentCtx context.Context, url, secret, what string) (v T, err error) {
	var zero T

	client := http.Client{Timeout: 10 * time.Second}

	req, err := http.NewRequestWithContext(parentCtx, http.MethodGet, url, nil)
	if err != nil {
		return zero, fmt.Errorf("failed to create request to fetch %s: %w", what, err)
	}

	req = auth.AddAuthToRequest(req, secret)

	res, err := client.Do(req)
	if err != nil {
		return zero, fmt.Errorf("failed to perform request to fetch %s: %w", what, err)
	}

	defer func() {
		// Checking for nil err to avoid overwriting previous errors
		if closeErr := res.Body.Close(); closeErr != nil && err == nil {
			err = fmt.Errorf("error while closing request body: %w", closeErr)
		}
	}()

	if res.StatusCode != http.StatusOK {
		return zero, fmt.Errorf("failed to fetch %s: non-200 status code. %s", what, res.Status)
	}

	err = json.NewDecoder(res.Body).Decode(&v)
	if err != nil {
		return zero, fmt.Errorf("failed to decode %s response: %w", what, err)
	}

	return v, nil
}
