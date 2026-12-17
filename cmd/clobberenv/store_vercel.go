package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

// Store is the seam a second backend (Doppler) attaches to: one method, list what the store
// holds for a service at a tier.
type Store interface {
	List(service, tier string) (map[string]string, error)
}

// vercelStore reads GET /v10/projects/clobber-env-<service>/env?decrypt=true.
type vercelStore struct {
	token  string
	teamID string
	slug   string
	http   *http.Client
}

func newVercelStore(token, teamID, slug string) *vercelStore {
	return &vercelStore{token: token, teamID: teamID, slug: slug, http: http.DefaultClient}
}

type vercelEnvResponse struct {
	Envs []struct {
		Key    string   `json:"key"`
		Value  string   `json:"value"`
		Target []string `json:"target"`
	} `json:"envs"`
}

func (s *vercelStore) List(service, tier string) (map[string]string, error) {
	url := fmt.Sprintf("https://api.vercel.com/v10/projects/clobber-env-%s/env?decrypt=true", service)
	if s.teamID != "" {
		url += "&teamId=" + s.teamID
	} else if s.slug != "" {
		url += "&slug=" + s.slug
	}
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+s.token)

	resp, err := s.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("vercel: GET %s: %w", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("vercel: GET %s: status %d", url, resp.StatusCode)
	}

	var body vercelEnvResponse
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return nil, fmt.Errorf("vercel: decode %s: %w", url, err)
	}

	out := map[string]string{}
	for _, e := range body.Envs {
		if !targetsInclude(e.Target, tier) {
			continue
		}
		out[e.Key] = e.Value
	}
	return out, nil
}

func targetsInclude(targets []string, tier string) bool {
	for _, t := range targets {
		if t == tier {
			return true
		}
	}
	return false
}

// loadToken finds the Vercel token in CLOBBER_ENV_TOKEN or ~/.config/clobber/bootstrap.env,
// never as a command line flag: that would put it in a shell history or a transcript.
func loadToken() (string, error) {
	if t := os.Getenv("CLOBBER_ENV_TOKEN"); t != "" {
		return t, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("no CLOBBER_ENV_TOKEN and no home directory to find bootstrap.env: %w", err)
	}
	path := filepath.Join(home, ".config", "clobber", "bootstrap.env")
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("no CLOBBER_ENV_TOKEN and %s: %w", path, err)
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if strings.HasPrefix(line, "CLOBBER_ENV_TOKEN=") {
			return strings.TrimPrefix(line, "CLOBBER_ENV_TOKEN="), nil
		}
	}
	return "", fmt.Errorf("CLOBBER_ENV_TOKEN not set and not found in %s", path)
}
