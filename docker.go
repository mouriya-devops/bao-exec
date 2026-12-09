package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

const defaultDockerSocket = "/var/run/docker.sock"

const (
	labelManagedBy = "managed-by"
	labelStack     = "bao-exec.stack"
	labelKey       = "bao-exec.key"
	labelSHA8      = "bao-exec.sha8"
	managedByValue = "bao-exec"
)

type dockerClient struct {
	socket string
	http   *http.Client
}

type managedSecret struct {
	id   string
	name string
}

type engineResponse struct {
	status int
	body   []byte
}

func dockerSocketPath() (string, error) {
	host := strings.TrimSpace(os.Getenv("DOCKER_HOST"))
	if host == "" {
		return defaultDockerSocket, nil
	}
	path, ok := strings.CutPrefix(host, "unix://")
	if !ok || path == "" {
		return "", fail(catConfig, "DOCKER_HOST must be a unix://<socket path> address")
	}
	return path, nil
}

func newDockerClient(socket string) *dockerClient {
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", socket)
		},
	}
	return &dockerClient{socket: socket, http: &http.Client{Transport: transport, Timeout: 30 * time.Second}}
}

func (d *dockerClient) do(method, path string, body []byte) (engineResponse, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, "http://docker"+path, reader)
	if err != nil {
		return engineResponse{}, fail(catInternal, "cannot build Docker Engine request %s %s", method, path)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := d.http.Do(req)
	if err != nil {
		return engineResponse{}, fail(catDocker, "cannot reach the Docker Engine at %s", d.socket)
	}
	defer resp.Body.Close()
	payload, err := io.ReadAll(resp.Body)
	if err != nil {
		return engineResponse{}, fail(catDocker, "cannot read the Docker Engine response to %s %s", method, path)
	}
	return engineResponse{status: resp.StatusCode, body: payload}, nil
}

func engineFailure(action string, resp engineResponse) error {
	var parsed struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(resp.body, &parsed) == nil && parsed.Message != "" {
		return fail(catDocker, "%s: HTTP %d: %s", action, resp.status, parsed.Message)
	}
	return fail(catDocker, "%s: HTTP %d", action, resp.status)
}

func (d *dockerClient) requireSwarmManager() error {
	resp, err := d.do(http.MethodGet, "/info", nil)
	if err != nil {
		return err
	}
	if resp.status != http.StatusOK {
		return engineFailure("reading Docker Engine info", resp)
	}
	var parsed struct {
		Swarm struct {
			LocalNodeState   string `json:"LocalNodeState"`
			ControlAvailable bool   `json:"ControlAvailable"`
		} `json:"Swarm"`
	}
	if err := json.Unmarshal(resp.body, &parsed); err != nil {
		return fail(catDocker, "Docker Engine info is not valid JSON")
	}
	if parsed.Swarm.LocalNodeState != "active" || !parsed.Swarm.ControlAvailable {
		return fail(catDocker, "this Docker Engine is not an active Swarm manager (LocalNodeState=%q, ControlAvailable=%t)", parsed.Swarm.LocalNodeState, parsed.Swarm.ControlAvailable)
	}
	return nil
}

func (d *dockerClient) listManagedSecrets(stack string) ([]managedSecret, error) {
	filters, err := json.Marshal(map[string][]string{"label": {labelManagedBy + "=" + managedByValue, labelStack + "=" + stack}})
	if err != nil {
		return nil, fail(catInternal, "cannot encode secret filters")
	}
	resp, err := d.do(http.MethodGet, "/secrets?filters="+url.QueryEscape(string(filters)), nil)
	if err != nil {
		return nil, err
	}
	if resp.status != http.StatusOK {
		return nil, engineFailure("listing secrets", resp)
	}
	var parsed []struct {
		ID   string `json:"ID"`
		Spec struct {
			Name   string            `json:"Name"`
			Labels map[string]string `json:"Labels"`
		} `json:"Spec"`
	}
	if err := json.Unmarshal(resp.body, &parsed); err != nil {
		return nil, fail(catDocker, "secret list is not valid JSON")
	}
	var secrets []managedSecret
	for _, entry := range parsed {
		if entry.Spec.Labels[labelManagedBy] != managedByValue || entry.Spec.Labels[labelStack] != stack {
			continue
		}
		secrets = append(secrets, managedSecret{id: entry.ID, name: entry.Spec.Name})
	}
	return secrets, nil
}

func (d *dockerClient) createSecret(stack string, secret plannedSecret) error {
	payload, err := json.Marshal(struct {
		Name   string            `json:"Name"`
		Data   string            `json:"Data"`
		Labels map[string]string `json:"Labels"`
	}{
		Name: secret.name,
		Data: base64.StdEncoding.EncodeToString([]byte(secret.value)),
		Labels: map[string]string{
			labelManagedBy: managedByValue,
			labelStack:     stack,
			labelKey:       secret.key,
			labelSHA8:      secret.sha8,
		},
	})
	if err != nil {
		return fail(catInternal, "cannot encode secret %s", secret.name)
	}
	resp, err := d.do(http.MethodPost, "/secrets/create", payload)
	if err != nil {
		return err
	}
	switch {
	case resp.status == http.StatusCreated, resp.status == http.StatusOK, resp.status == http.StatusConflict:
		return nil
	}
	return engineFailure("creating secret "+secret.name, resp)
}

func (d *dockerClient) removeSecret(secret managedSecret) error {
	resp, err := d.do(http.MethodDelete, "/secrets/"+url.PathEscape(secret.id), nil)
	if err != nil {
		return err
	}
	switch {
	case resp.status >= 200 && resp.status < 300,
		resp.status == http.StatusNotFound,
		resp.status == http.StatusConflict,
		bytes.Contains(resp.body, []byte("is in use")):
		return nil
	}
	return engineFailure("removing secret "+secret.name, resp)
}
