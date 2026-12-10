package internal

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"samuelemusiani/sasso/internal/auth"
)

func FetchWireguard(parentCtx context.Context, endpoint, secret string) (wg *Wireguard, err error) {
	client := http.Client{Timeout: 10 * time.Second}

	req, err := http.NewRequestWithContext(parentCtx, http.MethodGet, endpoint+"/internal/vpn/wireguard", nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request to fetch vpn status: %w", err)
	}

	req = auth.AddAuthToRequest(req, secret)

	res, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to perform request to fetch vpn status: %w", err)
	}

	defer func() {
		if closeErr := res.Body.Close(); closeErr != nil && err == nil {
			err = fmt.Errorf("error while closing request body: %w", closeErr)
		}
	}()

	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("failed to fetch vpn status: non-200 status code. %s", res.Status)
	}

	wg = &Wireguard{}

	err = json.NewDecoder(res.Body).Decode(wg)
	if err != nil {
		return nil, fmt.Errorf("failed to decode vpn status: %w", err)
	}

	return wg, nil
}
