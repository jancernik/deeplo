// Package client provides a Go client for the deeplo admin API.
// It connects over a Unix socket and returns typed responses.
package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/jancernik/deeplo/internal/api"
)

type Client struct {
	httpClient *http.Client
	// Has no overall timeout, for responses that last as long as a run.
	streamClient *http.Client
	socket       string
}

func New(socketPath string) *Client {
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socketPath)
		},
	}
	return &Client{
		socket:       socketPath,
		httpClient:   &http.Client{Transport: transport, Timeout: 60 * time.Second},
		streamClient: &http.Client{Transport: transport},
	}
}

func (client *Client) Health(ctx context.Context) (*api.HealthResponse, error) {
	var resp api.HealthResponse
	if err := client.get(ctx, "/api/v1/health", &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (client *Client) Status(ctx context.Context) (*api.StatusResponse, error) {
	var resp api.StatusResponse
	if err := client.get(ctx, "/api/v1/status", &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (client *Client) Runs(ctx context.Context, project, host string, limit int) (*api.RunsResponse, error) {
	query := url.Values{}
	if project != "" {
		query.Set("project", project)
	}
	if host != "" {
		query.Set("host", host)
	}
	if limit > 0 {
		query.Set("limit", strconv.Itoa(limit))
	}
	var resp api.RunsResponse
	if err := client.get(ctx, withQuery("/api/v1/runs", query), &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (client *Client) RunLog(ctx context.Context, id string) (string, error) {
	resp, err := client.do(ctx, http.MethodGet, runLogPath(id))
	if err != nil {
		return "", err
	}
	defer client.closeBody(resp)
	if err := runLogError(resp, id); err != nil {
		return "", err
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("read log: %w", err)
	}
	return string(data), nil
}

// Copies the log of run id to w as the daemon writes it and returns the run's
// final status. Fails if the stream ends before the run finishes.
func (client *Client) FollowRunLog(ctx context.Context, id string, w io.Writer) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://deeplo"+runLogPath(id)+"?follow=true", nil)
	if err != nil {
		return "", fmt.Errorf("build request: %w", err)
	}
	resp, err := client.streamClient.Do(req)
	if err != nil {
		return "", client.dialErr(err)
	}
	defer client.closeBody(resp)
	if err := runLogError(resp, id); err != nil {
		return "", err
	}
	if _, err := io.Copy(w, resp.Body); err != nil {
		return "", fmt.Errorf("read log: %w", err)
	}
	status := resp.Trailer.Get(api.RunStatusTrailer)
	if status == "" {
		return "", fmt.Errorf("log stream ended before run %s finished", id)
	}
	return status, nil
}

// Selects the container logs of a project. See service.LogsRequest.
type LogsOptions struct {
	Host     string
	Services []string
	Tail     string
	Follow   bool
}

// Copies the container logs of project to w as they arrive. Fails if the stream
// ends without a status, as when the daemon stops.
func (client *Client) Logs(ctx context.Context, project string, options LogsOptions, w io.Writer) error {
	query := url.Values{"project": {project}}
	if options.Host != "" {
		query.Set("host", options.Host)
	}
	for _, service := range options.Services {
		query.Add("service", service)
	}
	if options.Tail != "" {
		query.Set("tail", options.Tail)
	}
	if options.Follow {
		query.Set("follow", "true")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://deeplo"+withQuery("/api/v1/logs", query), nil)
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	resp, err := client.streamClient.Do(req)
	if err != nil {
		return client.dialErr(err)
	}
	defer client.closeBody(resp)
	if resp.StatusCode != http.StatusOK {
		if message := errorMessage(resp); message != "" {
			return fmt.Errorf("%s", message)
		}
		return fmt.Errorf("server error: %s", resp.Status)
	}
	if _, err := io.Copy(w, resp.Body); err != nil {
		return fmt.Errorf("read logs: %w", err)
	}
	switch status := resp.Trailer.Get(api.LogsStatusTrailer); status {
	case "ok":
		return nil
	case "":
		return fmt.Errorf("log stream ended early, the daemon may have stopped")
	default:
		return fmt.Errorf("%s", status)
	}
}

func runLogPath(id string) string {
	return "/api/v1/runs/" + url.PathEscape(id) + "/log"
}

func runLogError(resp *http.Response, id string) error {
	if resp.StatusCode == http.StatusOK {
		return nil
	}
	if message := errorMessage(resp); message != "" {
		return fmt.Errorf("%s", message)
	}
	if resp.StatusCode == http.StatusNotFound {
		return fmt.Errorf("run log not found: %s", id)
	}
	return fmt.Errorf("server error: %s", resp.Status)
}

func (client *Client) Refresh(ctx context.Context) (*api.RefreshResponse, error) {
	var resp api.RefreshResponse
	if err := client.post(ctx, "/api/v1/refresh", &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (client *Client) Probe(ctx context.Context) (*api.ProbeResponse, error) {
	var resp api.ProbeResponse
	if err := client.post(ctx, "/api/v1/probe", &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (client *Client) Reload(ctx context.Context) (*api.ReloadResponse, error) {
	var resp api.ReloadResponse
	if err := client.post(ctx, "/api/v1/reload", &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (client *Client) Deploy(ctx context.Context, project, host string, pull bool) (*api.DeployResponse, error) {
	query := targetQuery(project, host)
	if pull {
		query.Set("pull", "true")
	}
	var resp api.DeployResponse
	if err := client.post(ctx, withQuery("/api/v1/deploy", query), &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// Queues a rollback. An empty release selects the previous one of each host.
func (client *Client) Rollback(ctx context.Context, project, host, release string) (*api.DeployResponse, error) {
	query := targetQuery(project, host)
	if release != "" {
		query.Set("release", release)
	}
	var resp api.DeployResponse
	if err := client.post(ctx, withQuery("/api/v1/rollback", query), &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (client *Client) Releases(ctx context.Context, project, host string) (*api.ReleasesResponse, error) {
	var resp api.ReleasesResponse
	if err := client.get(ctx, withQuery("/api/v1/releases", targetQuery(project, host)), &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// Selects a project on every host, or only on host.
func targetQuery(project, host string) url.Values {
	query := url.Values{"project": {project}}
	if host != "" {
		query.Set("host", host)
	}
	return query
}

func withQuery(path string, query url.Values) string {
	if len(query) == 0 {
		return path
	}
	return path + "?" + query.Encode()
}

// Builds and sends a request to path, returns the response.
func (client *Client) do(ctx context.Context, method, path string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, "http://deeplo"+path, nil)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	resp, err := client.httpClient.Do(req)
	if err != nil {
		return nil, client.dialErr(err)
	}
	return resp, nil
}

// Closes the response body, logs any error.
func (client *Client) closeBody(resp *http.Response) {
	if err := resp.Body.Close(); err != nil {
		slog.Warn("close response body", "err", err)
	}
}

func (client *Client) get(ctx context.Context, path string, out any) error {
	resp, err := client.do(ctx, http.MethodGet, path)
	if err != nil {
		return err
	}
	defer client.closeBody(resp)
	return client.decode(resp, out)
}

func (client *Client) post(ctx context.Context, path string, out any) error {
	resp, err := client.do(ctx, http.MethodPost, path)
	if err != nil {
		return err
	}
	defer client.closeBody(resp)
	return client.decode(resp, out)
}

func (client *Client) decode(resp *http.Response, out any) error {
	if resp.StatusCode >= 400 {
		if message := errorMessage(resp); message != "" {
			return fmt.Errorf("%s", message)
		}
		if resp.StatusCode == http.StatusNotFound {
			return errors.New("the running daemon does not support this command, restart it after an update")
		}
		return fmt.Errorf("server returned %s", resp.Status)
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("decode response: %w", err)
	}
	return nil
}

// Returns the message from a JSON error body, or "" when there is none.
func errorMessage(resp *http.Response) string {
	var body struct{ Error string }
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return ""
	}
	return body.Error
}

func (client *Client) dialErr(err error) error {
	return fmt.Errorf("daemon not reachable at %s: %w\n  Is the daemon running? Run: deeplo health", client.socket, err)
}
