package main

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/constants"
)

// askHealth asks the instance that runs with this config, at the address the config gives it,
// so that an installer or a container need not know that address.
func askHealth(file string) error {
	cfg, err := config.Load(file)
	if err != nil {
		return err
	}
	url := ownAddress(cfg) + constants.DefaultHealthCheckEndpoint
	// A transport of its own, because a proxy from the environment has no place in between.
	client := http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{}}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, url, http.NoBody)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s answers %s", url, resp.Status)
	}
	return nil
}
