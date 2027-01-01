package recoveryedge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"time"
)

type Worker struct {
	Coordinator, Cluster, Edge, Token, Admin string
	// Public is the host's translated addresses, as ReadAddressMap returns them.
	Public map[string]string
	HTTP   *http.Client
	Once   bool
}

func (w Worker) Cycle(ctx context.Context) error {
	u, err := url.Parse(w.Coordinator)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || w.HTTP == nil ||
		w.Cluster == "" ||
		w.Edge == "" ||
		w.Token == "" {
		return errors.New("verified HTTPS recovery coordinator and edge identity are required")
	}
	u.Path = "/v1/recovery-edge"
	u.RawQuery = url.Values{"cluster_id": []string{w.Cluster}}.Encode()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+w.Token)
	request.Header.Set("X-Brimble-LB-Edge", w.Edge)
	response, err := w.HTTP.Do(request)
	if err != nil {
		return errors.New("recovery coordinator unavailable")
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusNoContent {
		return nil
	}
	if response.StatusCode != http.StatusOK {
		return errors.New("recovery edge challenge is held")
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, (512<<10)+1))
	if err != nil || len(data) > 512<<10 {
		return errors.New("edge challenge exceeds its bound")
	}
	var c Challenge
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&c) != nil || c.Cluster != w.Cluster || c.Edge != w.Edge || !time.Now().Before(c.Expires) {
		return errors.New("edge challenge identity or expiry changed")
	}
	var trailing any
	if decoder.Decode(&trailing) != io.EOF {
		return errors.New("invalid edge challenge")
	}
	observation, err := Observe(ctx, c, w.Admin, w.Public)
	if err != nil {
		return err
	}
	encoded, err := json.Marshal(observation)
	if err != nil {
		return err
	}
	report, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(encoded))
	if err != nil {
		return err
	}
	report.Header.Set("Authorization", "Bearer "+w.Token)
	report.Header.Set("X-Brimble-LB-Edge", w.Edge)
	report.Header.Set("Content-Type", "application/json")
	accepted, err := w.HTTP.Do(report)
	if err != nil {
		return errors.New("edge proof report outcome is unknown")
	}
	defer accepted.Body.Close()
	if accepted.StatusCode != http.StatusNoContent {
		return errors.New("current edge proof was not accepted")
	}
	return nil
}

func (w Worker) Run(ctx context.Context, report func(error)) error {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	for {
		turn, cancel := context.WithTimeout(ctx, 25*time.Second)
		err := w.Cycle(turn)
		cancel()
		if w.Once {
			return err
		}
		if report != nil {
			report(err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}
