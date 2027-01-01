package main

import (
	"fmt"
	"net"
	"net/http"
	"strconv"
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
	// An address for "everywhere", such as 0.0.0.0, reaches this machine when it is dialled.
	url := "http://" + net.JoinHostPort(cfg.Server.Host, strconv.Itoa(cfg.Server.Port)) + constants.DefaultHealthCheckEndpoint
	// A transport of its own, because a proxy from the environment has no place in between.
	client := http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{}}
	resp, err := client.Get(url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s answers %s", url, resp.Status)
	}
	return nil
}
