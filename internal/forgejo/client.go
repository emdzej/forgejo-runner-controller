// Package forgejo is a minimal client for the Forgejo admin API used to manage runners.
package forgejo

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
)

// ErrNotFound is returned when the requested object does not exist.
var ErrNotFound = errors.New("not found")

// Runner statuses reported by Forgejo.
const (
	StatusOffline = "offline"
	StatusIdle    = "idle"
	StatusActive  = "active"
)

// JobStatusWaiting is the status of a job no runner has taken yet.
const JobStatusWaiting = "waiting"

// Job is a workflow job as returned by Forgejo.
type Job struct {
	ID     int64    `json:"id"`
	Handle string   `json:"handle"`
	Name   string   `json:"name"`
	RunsOn []string `json:"runs_on"`
	Status string   `json:"status"`
}

// Runner is a runner registration.
type Runner struct {
	ID          int64    `json:"id"`
	UUID        string   `json:"uuid"`
	Name        string   `json:"name"`
	Status      string   `json:"status"`
	Labels      []string `json:"labels"`
	Description string   `json:"description"`
	Ephemeral   bool     `json:"ephemeral"`
}

// Registration holds the credentials of a newly registered runner.
type Registration struct {
	ID    int64  `json:"id"`
	UUID  string `json:"uuid"`
	Token string `json:"token"`
}

// Client talks to the Forgejo API with an admin token.
type Client struct {
	baseURL   string
	tokenFile string
	http      *http.Client
}

// New returns a client for the instance at baseURL that reads its token from tokenFile.
func New(baseURL, tokenFile string, httpClient *http.Client) *Client {
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	return &Client{baseURL: strings.TrimSuffix(baseURL, "/"), tokenFile: tokenFile, http: httpClient}
}

// WaitingJobs returns the jobs waiting for a runner whose labels cover all of the job's
// runs-on labels.
func (c *Client) WaitingJobs(ctx context.Context, labels []string) ([]Job, error) {
	var jobs []Job
	q := url.Values{"labels": {strings.Join(labels, ",")}}
	if err := c.do(ctx, http.MethodGet, "/admin/actions/runners/jobs?"+q.Encode(), nil, &jobs); err != nil {
		return nil, err
	}
	waiting := jobs[:0]
	for _, j := range jobs {
		if j.Status == JobStatusWaiting {
			waiting = append(waiting, j)
		}
	}
	return waiting, nil
}

// RegisterRunner registers an instance-wide runner.
func (c *Client) RegisterRunner(ctx context.Context, name, description string, ephemeral bool) (*Registration, error) {
	body := map[string]any{"name": name, "description": description, "ephemeral": ephemeral}
	var reg Registration
	if err := c.do(ctx, http.MethodPost, "/admin/actions/runners", body, &reg); err != nil {
		return nil, err
	}
	return &reg, nil
}

// GetRunner returns the runner with the given ID, or ErrNotFound.
func (c *Client) GetRunner(ctx context.Context, id int64) (*Runner, error) {
	var r Runner
	if err := c.do(ctx, http.MethodGet, "/admin/actions/runners/"+strconv.FormatInt(id, 10), nil, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

// ListRunners returns all instance-wide runners.
func (c *Client) ListRunners(ctx context.Context) ([]Runner, error) {
	const limit = 50
	var all []Runner
	for page := 1; ; page++ {
		var runners []Runner
		path := fmt.Sprintf("/admin/actions/runners?page=%d&limit=%d", page, limit)
		if err := c.do(ctx, http.MethodGet, path, nil, &runners); err != nil {
			return nil, err
		}
		all = append(all, runners...)
		if len(runners) < limit {
			return all, nil
		}
	}
}

// DeleteRunner removes a runner registration. Deleting a runner that no longer exists
// is not an error.
func (c *Client) DeleteRunner(ctx context.Context, id int64) error {
	err := c.do(ctx, http.MethodDelete, "/admin/actions/runners/"+strconv.FormatInt(id, 10), nil, nil)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	return err
}

func (c *Client) token() (string, error) {
	data, err := os.ReadFile(c.tokenFile)
	if err != nil {
		return "", fmt.Errorf("read token: %w", err)
	}
	token := strings.TrimSpace(string(data))
	if token == "" {
		return "", fmt.Errorf("token file %s is empty", c.tokenFile)
	}
	return token, nil
}

func (c *Client) do(ctx context.Context, method, path string, body, out any) error {
	token, err := c.token()
	if err != nil {
		return err
	}
	var reqBody io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reqBody = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+"/api/v1"+path, reqBody)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "token "+token)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusNotFound {
		return fmt.Errorf("%s %s: %w", method, path, ErrNotFound)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("%s %s: %s: %s", method, path, resp.Status, strings.TrimSpace(string(msg)))
	}
	if out == nil {
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("%s %s: decode response: %w", method, path, err)
	}
	return nil
}
