// Package docker is the web UI's only way to talk to Docker. It is read-only
// by construction: every request is a GET, and only the paths listed in
// allowedPath can be requested. The bash engine does all the changing
// (stop, rename, create, remove) through docker-cli; the UI only looks.
//
// A plain HTTP client over the Unix socket is used instead of the Docker SDK.
// The UI needs three read calls, and the SDK would add a large dependency
// tree, and its advisories, to an image that holds the Docker socket.
package docker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"time"
)

// DefaultSocket is where the Docker socket is mounted in CNAF.
const DefaultSocket = "/var/run/docker.sock"

// Client is a read-only Docker API client.
type Client struct {
	http   *http.Client
	stream *http.Client // no overall timeout, for /events
}

// New returns a client for the Docker socket at path.
func New(path string) *Client {
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", path)
		},
		// The socket is local; never route through a proxy from the
		// environment.
		Proxy:               nil,
		MaxIdleConns:        4,
		IdleConnTimeout:     30 * time.Second,
		DisableCompression:  true,
		TLSHandshakeTimeout: 0,
	}
	return &Client{
		http:   &http.Client{Transport: tr, Timeout: 15 * time.Second},
		stream: &http.Client{Transport: tr},
	}
}

// allowedPath lists the only Docker API paths the UI may request. Keep this
// list to reads. lockin_test.go fails if a write endpoint or another HTTP
// method appears in this package.
var allowedPath = []*regexp.Regexp{
	regexp.MustCompile(`^/_ping$`),
	regexp.MustCompile(`^/events$`),
	regexp.MustCompile(`^/containers/json$`),
	regexp.MustCompile(`^/containers/[A-Za-z0-9][A-Za-z0-9_.-]{0,127}/json$`),
}

func isAllowed(path string) bool {
	for _, re := range allowedPath {
		if re.MatchString(path) {
			return true
		}
	}
	return false
}

// ErrNotFound is returned when Docker answers 404.
var ErrNotFound = errors.New("docker: not found")

// ErrNotAllowed is returned for a path outside the allowlist, for example a
// container name with characters Docker names cannot have.
var ErrNotAllowed = errors.New("docker: path not allowed")

// get performs a GET on an allowed path and decodes the JSON answer into v.
func (c *Client) get(ctx context.Context, path string, query url.Values, v any) error {
	if !isAllowed(path) {
		return fmt.Errorf("%w: %q", ErrNotAllowed, path)
	}
	u := url.URL{Scheme: "http", Host: "docker", Path: path, RawQuery: query.Encode()}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
	}()
	if resp.StatusCode == http.StatusNotFound {
		return ErrNotFound
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("docker: %s answered %d", path, resp.StatusCode)
	}
	if v == nil {
		return nil
	}
	// A host with many containers gives a large list; 32 MiB is far above
	// anything real and stops a runaway answer.
	return json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(v)
}

// Ping checks that Docker answers.
func (c *Client) Ping(ctx context.Context) error {
	return c.get(ctx, "/_ping", nil, nil)
}

// ContainerSummary is the part of GET /containers/json the UI uses.
type ContainerSummary struct {
	ID         string            `json:"Id"`
	Names      []string          `json:"Names"`
	Image      string            `json:"Image"`
	State      string            `json:"State"`
	Status     string            `json:"Status"`
	Labels     map[string]string `json:"Labels"`
	HostConfig struct {
		NetworkMode string `json:"NetworkMode"`
	} `json:"HostConfig"`
}

// Name returns the container's name without the leading slash.
func (s ContainerSummary) Name() string {
	if len(s.Names) == 0 {
		return ""
	}
	n := s.Names[0]
	if len(n) > 0 && n[0] == '/' {
		n = n[1:]
	}
	return n
}

// List returns all containers, running or not.
func (c *Client) List(ctx context.Context) ([]ContainerSummary, error) {
	var out []ContainerSummary
	err := c.get(ctx, "/containers/json", url.Values{"all": {"1"}}, &out)
	return out, err
}

// ContainerDetail is the part of GET /containers/{id}/json the UI uses.
// Config.Env is deliberately left out: the UI never needs a container's
// environment, so it is never decoded and cannot leak.
type ContainerDetail struct {
	ID    string `json:"Id"`
	Name  string `json:"Name"`
	State struct {
		Status    string `json:"Status"`
		Running   bool   `json:"Running"`
		StartedAt string `json:"StartedAt"`
		Health    *struct {
			Status string `json:"Status"`
		} `json:"Health"`
	} `json:"State"`
	HostConfig struct {
		NetworkMode string `json:"NetworkMode"`
	} `json:"HostConfig"`
	Config struct {
		Image  string            `json:"Image"`
		Labels map[string]string `json:"Labels"`
	} `json:"Config"`
}

// Inspect returns one container by name or id. ErrNotFound when it does not
// exist.
func (c *Client) Inspect(ctx context.Context, nameOrID string) (*ContainerDetail, error) {
	var out ContainerDetail
	if err := c.get(ctx, "/containers/"+nameOrID+"/json", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// containerEvents are the Docker events that change what the overview shows.
var containerEvents = []string{"create", "start", "stop", "die", "destroy", "rename", "pause", "unpause", "health_status"}

// Events follows Docker's container events and calls changed for each one,
// until ctx ends or the connection drops. It returns the reason it stopped.
func (c *Client) Events(ctx context.Context, changed func()) error {
	filters, _ := json.Marshal(map[string][]string{"type": {"container"}, "event": containerEvents})
	u := url.URL{Scheme: "http", Host: "docker", Path: "/events", RawQuery: url.Values{"filters": {string(filters)}}.Encode()}
	if !isAllowed(u.Path) {
		return ErrNotAllowed
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return err
	}
	resp, err := c.stream.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("docker: /events answered %d", resp.StatusCode)
	}
	// Only that something happened matters; the overview reads the new
	// state itself. Docker writes one JSON object per line; a line over
	// 1 MiB ends the stream instead of growing the buffer.
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 4096), 1<<20)
	for sc.Scan() {
		if len(bytes.TrimSpace(sc.Bytes())) > 0 {
			changed()
		}
	}
	if err := sc.Err(); err != nil {
		return err
	}
	return io.EOF
}
