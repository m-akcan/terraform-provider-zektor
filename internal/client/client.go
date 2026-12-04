// Package client is a small client for the parts of the Zektor.io REST API the
// provider uses. The types describe only the fields the provider reads.
package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// DefaultAPIURL is the public API.
const DefaultAPIURL = "https://api.zektor.io"

// Client calls the API with an access token from Settings → Access tokens.
type Client struct {
	BaseURL   string
	Token     string
	UserAgent string
	HTTP      *http.Client

	// PollInterval is how often background actions are checked. Tests shorten it.
	PollInterval time.Duration
	// MaxRetryWait is the longest Retry-After a request waits out before giving up.
	MaxRetryWait time.Duration
}

// New returns a client for baseURL (DefaultAPIURL when empty).
func New(baseURL, token, userAgent string) *Client {
	if baseURL == "" {
		baseURL = DefaultAPIURL
	}
	return &Client{
		BaseURL:      strings.TrimRight(baseURL, "/"),
		Token:        token,
		UserAgent:    userAgent,
		HTTP:         &http.Client{Timeout: 2 * time.Minute},
		PollInterval: 5 * time.Second,
		MaxRetryWait: 2 * time.Minute,
	}
}

// Error is a non-2xx answer, with the API's own sentence where it gave one.
type Error struct {
	Status  int
	Message string
}

func (e *Error) Error() string { return e.Message }

// IsTransient reports whether err may pass when the request is sent again: no
// answer at all (a client timeout included), a server or gateway error, or a rate
// limit. Whether the caller has stopped waiting is for its context to say.
func IsTransient(err error) bool {
	var apiErr *Error
	if errors.As(err, &apiErr) {
		return apiErr.Status >= 500 || apiErr.Status == http.StatusTooManyRequests
	}
	var urlErr *url.Error
	return errors.As(err, &urlErr)
}

// AnswerLost reports whether a request may have been carried out although its
// answer never arrived: the connection failed or was given up, or a gateway in front
// of the API answered for it.
func AnswerLost(err error) bool {
	var apiErr *Error
	if errors.As(err, &apiErr) {
		return apiErr.Status == 502 || apiErr.Status == 504 || (apiErr.Status >= 520 && apiErr.Status <= 530)
	}
	var urlErr *url.Error
	return errors.As(err, &urlErr)
}

// maxBackoff is the longest Retry waits between two tries.
const maxBackoff = time.Minute

// Retry calls fn until it succeeds, fails in a way another try won't change, or ctx
// ends, waiting twice as long after each transient failure.
func (c *Client) Retry(ctx context.Context, fn func() error) error {
	wait := c.PollInterval
	for {
		err := fn()
		if err == nil || !IsTransient(err) || ctx.Err() != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(wait):
		}
		wait = min(2*wait, maxBackoff)
	}
}

// IsNotFound reports whether err is a 404: gone, never this account's, or outside a pinned token's instance.
func IsNotFound(err error) bool {
	var apiErr *Error
	return errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound
}

func (c *Client) do(ctx context.Context, method, path string, body, out any) error {
	var payload []byte
	if body != nil {
		var err error
		if payload, err = json.Marshal(body); err != nil {
			return err
		}
	}

	for {
		req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, bytes.NewReader(payload))
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+c.Token)
		req.Header.Set("Accept", "application/json")
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if c.UserAgent != "" {
			req.Header.Set("User-Agent", c.UserAgent)
		}

		res, err := c.HTTP.Do(req)
		if err != nil {
			return fmt.Errorf("can't reach the Zektor API at %s: %w", c.BaseURL, err)
		}
		data, err := io.ReadAll(res.Body)
		res.Body.Close()
		if err != nil {
			return err
		}

		// Rate limits: wait out a short Retry-After, otherwise say how long it is.
		if res.StatusCode == http.StatusTooManyRequests {
			wait := retryAfter(res.Header.Get("Retry-After"))
			if wait > 0 && wait <= c.MaxRetryWait {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(wait):
					continue
				}
			}
			msg := sentence(data)
			if msg == "" {
				msg = "Too many requests"
				if wait > 0 {
					msg += fmt.Sprintf("; try again in %d minute(s)", int(wait.Minutes())+1)
				}
				msg += "."
			}
			return &Error{Status: res.StatusCode, Message: msg}
		}

		if res.StatusCode < 200 || res.StatusCode > 299 {
			return &Error{Status: res.StatusCode, Message: describe(res, data)}
		}
		if out == nil || res.StatusCode == http.StatusNoContent || len(bytes.TrimSpace(data)) == 0 {
			return nil
		}
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("unexpected answer from the Zektor API (%s %s): %w", method, path, err)
		}
		return nil
	}
}

func retryAfter(header string) time.Duration {
	if seconds, err := strconv.Atoi(strings.TrimSpace(header)); err == nil && seconds > 0 {
		return time.Duration(seconds) * time.Second
	}
	return 0
}

// describe turns a failed response into one sentence written for a person: never an
// HTML error page from a proxy in front of the API.
func describe(res *http.Response, data []byte) string {
	text := strings.TrimSpace(string(data))
	html := strings.Contains(strings.ToLower(res.Header.Get("Content-Type")), "html") || strings.HasPrefix(text, "<")
	gateway := res.StatusCode == 502 || res.StatusCode == 504 || (res.StatusCode >= 520 && res.StatusCode <= 530)
	if html || gateway || (res.StatusCode == 503 && text == "") {
		return fmt.Sprintf("Zektor's API is not responding right now (HTTP %d). Try again in a few minutes.", res.StatusCode)
	}
	msg := sentence(data)
	switch res.StatusCode {
	case http.StatusUnauthorized:
		return "The Zektor token was rejected: it is invalid, expired or revoked. Create a new one under Settings → Access tokens."
	case http.StatusForbidden:
		if msg == "" {
			return "This token isn't allowed to do that. Create a token with the missing scope under Settings → Access tokens."
		}
	case http.StatusNotFound:
		if msg == "" || regexp.MustCompile(`(?i)^not found\.?$`).MatchString(msg) {
			// A pinned token's refusal is problem+json, like every refusal of a token. A
			// feature that is off, or a route this API doesn't have, answers otherwise.
			if strings.Contains(strings.ToLower(res.Header.Get("Content-Type")), "problem+json") {
				return "Not found on this account. If the token is pinned to one instance, it can reach only that instance."
			}
			return "Not found: this isn't available on the Zektor API right now."
		}
	}
	if msg == "" {
		return fmt.Sprintf("The request failed (HTTP %d).", res.StatusCode)
	}
	return msg
}

// sentence is the body's message: plain text as it is, JSON reduced to its readable field.
func sentence(data []byte) string {
	text := strings.TrimSpace(string(data))
	if text == "" || !strings.ContainsAny(text[:1], `{["`) {
		return text
	}
	var value any
	if err := json.Unmarshal(data, &value); err != nil {
		return text
	}
	switch v := value.(type) {
	case string:
		return v
	case map[string]any:
		for _, key := range []string{"message", "error", "detail", "title"} {
			if s, ok := v[key].(string); ok && s != "" && !(key == "title" && v["errors"] != nil) {
				return s
			}
		}
		errs, ok := v["errors"].(map[string]any)
		if !ok {
			errs = v
		}
		for _, field := range errs {
			if list, ok := field.([]any); ok && len(list) > 0 {
				if s, ok := list[0].(string); ok {
					return s
				}
			}
		}
	}
	return ""
}

// ---- Plans and regions ----

// DockerImage is one engine version a plan can run, as a full image reference.
type DockerImage struct {
	ID      int64  `json:"id"`
	Version string `json:"version"`
}

// PricingTier is a plan.
type PricingTier struct {
	ID                      int64         `json:"id"`
	Name                    string        `json:"name"`
	MonthlyPriceEur         float64       `json:"monthlyPriceEur"`
	Product                 string        `json:"product"`
	ProductGroup            string        `json:"productGroup"`
	MemoryMb                *int64        `json:"memoryMb"`
	VCPUAllocation          *float64      `json:"vCpuAllocation"`
	StorageMb               *int64        `json:"storageMb"`
	StorageGbMonthlyPriceEu *float64      `json:"storageGbMonthlyPriceEur"`
	DockerImages            []DockerImage `json:"dockerImages"`
}

// Location is a region a database can be created in.
type Location struct {
	ID               int64   `json:"id"`
	Name             string  `json:"name"` // fsn1, hel1
	City             string  `json:"city"`
	Country          string  `json:"country"`
	RentingAvailable bool    `json:"rentingAvailable"`
	Region           string  `json:"region"`
	PriceIDs         []int64 `json:"priceIds"`
	MaxCopies        int64   `json:"maxCopies"`
	HAPriceIDs       []int64 `json:"haPriceIds"`
}

func (c *Client) ListPlans(ctx context.Context) ([]PricingTier, error) {
	var out []PricingTier
	return out, c.do(ctx, http.MethodGet, "/api/instances/pricing-tiers", nil, &out)
}

func (c *Client) ListLocations(ctx context.Context) ([]Location, error) {
	var out []Location
	return out, c.do(ctx, http.MethodGet, "/api/instances/available-locations", nil, &out)
}

// ---- Instances ----

// Instance is a database (or cache) as GET /api/instances/{id} reports it.
type Instance struct {
	ID                 int64        `json:"id"`
	Name               string       `json:"name"`
	Status             string       `json:"status"`
	Port               int64        `json:"port"`
	Location           string       `json:"location"` // the city, e.g. Falkenstein
	ClusterID          *int64       `json:"clusterId"`
	IsBranch           bool         `json:"isBranch"`
	Copies             int64        `json:"copies"`
	FailureMessage     *string      `json:"failureMessage"`
	PricingTier        PricingTier  `json:"pricingTier"`
	DockerImage        *DockerImage `json:"dockerImage"`
	DBName             *string      `json:"dbName"`
	DBStorageLimitMb   *int64       `json:"dbStorageLimitMb"`
	EnableAutoScale    bool         `json:"enableAutoScale"`
	AutoScalingLimitGb int64        `json:"autoScalingLimitGb"`
	StorageGrowable    bool         `json:"storageGrowable"`
	StorageMaxGb       int64        `json:"storageMaxGb"`
	CreatedAt          string       `json:"createdAt"`
}

// Created is when the instance was created; false when the API didn't say.
func (i *Instance) Created() (time.Time, bool) {
	if t, err := time.Parse(time.RFC3339Nano, i.CreatedAt); err == nil {
		return t, true
	}
	// Without a zone it is UTC.
	t, err := time.Parse("2006-01-02T15:04:05.999999999", i.CreatedAt)
	return t, err == nil
}

type CreateInstanceRequest struct {
	Name          string `json:"name"`
	Location      int64  `json:"location"`
	PriceID       int64  `json:"priceId"`
	DockerImageID *int64 `json:"dockerImageId,omitempty"`
	Copies        *int64 `json:"copies,omitempty"`
}

type CreateInstanceResponse struct {
	InstanceID int64 `json:"instanceId"`
	ActionID   int64 `json:"actionId"`
}

// Connection is GET /api/instances/{id}/connection. For Postgres it carries no password.
type Connection struct {
	Host         string `json:"host"`
	Port         int64  `json:"port"`
	PooledPort   *int64 `json:"pooledPort"`
	ReadOnlyPort *int64 `json:"readOnlyPort"`
}

// ListInstances is the account's databases and caches, without those in error.
func (c *Client) ListInstances(ctx context.Context) ([]Instance, error) {
	var out []Instance
	return out, c.do(ctx, http.MethodGet, "/api/instances", nil, &out)
}

func (c *Client) GetInstance(ctx context.Context, id string) (*Instance, error) {
	var out Instance
	if err := c.do(ctx, http.MethodGet, "/api/instances/"+id, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) CreateInstance(ctx context.Context, req CreateInstanceRequest) (*CreateInstanceResponse, error) {
	var out CreateInstanceResponse
	if err := c.do(ctx, http.MethodPost, "/api/instances", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) RenameInstance(ctx context.Context, id, name string) error {
	return c.do(ctx, http.MethodPatch, "/api/instances/"+id, map[string]string{"name": name}, nil)
}

// ScaleInstance moves an instance to another plan; upScale says which way it goes.
func (c *Client) ScaleInstance(ctx context.Context, id string, tierID int64, upScale bool) (int64, error) {
	var out struct {
		ID int64 `json:"id"`
	}
	err := c.do(ctx, http.MethodPost, "/api/instances/"+id+"/scale",
		map[string]any{"pricingTierId": tierID, "upScale": upScale}, &out)
	return out.ID, err
}

// GrowStorage grows a database's storage online. It never shrinks.
func (c *Client) GrowStorage(ctx context.Context, id string, sizeGb int64) (int64, error) {
	var out struct {
		ID int64 `json:"id"`
	}
	err := c.do(ctx, http.MethodPost, "/api/instances/"+id+"/storage/grow", map[string]int64{"sizeGb": sizeGb}, &out)
	return out.ID, err
}

// StorageSettings is the automatic growth of a database's storage.
type StorageSettings struct {
	EnableAutoScale    *bool  `json:"enableAutoScale,omitempty"`
	AutoScalingLimitGb *int64 `json:"autoScalingLimitGb,omitempty"`
}

func (c *Client) UpdateStorageSettings(ctx context.Context, id string, s StorageSettings) error {
	return c.do(ctx, http.MethodPatch, "/api/instances/"+id+"/storage", s, nil)
}

func (c *Client) DeleteInstance(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodDelete, "/api/instances/"+id, nil, nil)
}

func (c *Client) GetConnection(ctx context.Context, id string) (*Connection, error) {
	var out Connection
	if err := c.do(ctx, http.MethodGet, "/api/instances/"+id+"/connection", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ---- Background actions ----

type Action struct {
	ID           int64           `json:"id"`
	Status       json.RawMessage `json:"status"` // a number or a name, depending on the API's serializer
	ErrorMessage *string         `json:"errorMessage"`
}

// state is Running, Success or Failure.
func (a *Action) state() string {
	raw := strings.Trim(string(a.Status), `"`)
	switch raw {
	case "0":
		return "Running"
	case "1":
		return "Success"
	case "2":
		return "Failure"
	}
	return raw
}

// ActionFailedError is an action that ended in Failure. Every other error from
// WaitForAction leaves the outcome open: the work may still succeed.
type ActionFailedError struct {
	What, Reason string
}

func (e *ActionFailedError) Error() string { return e.What + " failed: " + e.Reason }

// WaitForAction returns when the action succeeded, with an *ActionFailedError when
// it failed, or with another error when Terraform stopped waiting or the action
// can't be read. Errors that may pass, such as a gateway's, are tried again.
func (c *Client) WaitForAction(ctx context.Context, actionID int64, what string) error {
	for {
		var action Action
		err := c.Retry(ctx, func() error {
			return c.do(ctx, http.MethodGet, fmt.Sprintf("/api/actions/%d", actionID), nil, &action)
		})
		if err != nil {
			if ctx.Err() != nil {
				return fmt.Errorf("%s is still running: %w. Check it in the dashboard", what, ctx.Err())
			}
			return fmt.Errorf("%s was accepted, but its progress couldn't be read: %w", what, err)
		}
		switch action.state() {
		case "Success":
			return nil
		case "Failure":
			reason := "the API gave no reason"
			if action.ErrorMessage != nil && strings.TrimSpace(*action.ErrorMessage) != "" {
				reason = strings.TrimSpace(*action.ErrorMessage)
			}
			return &ActionFailedError{What: what, Reason: reason}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s is still running: %w. Check it in the dashboard", what, ctx.Err())
		case <-time.After(c.PollInterval):
		}
	}
}

// ---- Roles ----

// Role is a Postgres login role as the list reports it.
type Role struct {
	ID          int64    `json:"id"`
	InstanceID  int64    `json:"instanceId"`
	Name        string   `json:"name"`
	Username    string   `json:"username"`
	IsDefault   bool     `json:"isDefault"`
	IsSuperuser bool     `json:"isSuperuser"`
	IsBootstrap bool     `json:"isBootstrap"`
	ExpiresAt   *string  `json:"expiresAt"`
	Attributes  []string `json:"attributes"`
}

// RoleCredentials is the answer to creating a role: the only time its password exists.
type RoleCredentials struct {
	RoleID           int64    `json:"roleId"`
	Name             string   `json:"name"`
	User             string   `json:"user"`
	Host             string   `json:"host"`
	Port             int64    `json:"port"`
	Password         *string  `json:"password"`
	ConnectionString *string  `json:"connectionString"`
	IsDefault        bool     `json:"isDefault"`
	IsSuperuser      bool     `json:"isSuperuser"`
	Attributes       []string `json:"attributes"`
}

type CreateRoleRequest struct {
	Name       string   `json:"name"`
	IsDefault  bool     `json:"isDefault"`
	Attributes []string `json:"attributes"`
}

func (c *Client) ListRoles(ctx context.Context, instanceID string) ([]Role, error) {
	var out []Role
	return out, c.do(ctx, http.MethodGet, "/api/instances/"+instanceID+"/roles", nil, &out)
}

func (c *Client) CreateRole(ctx context.Context, instanceID string, req CreateRoleRequest) (*RoleCredentials, error) {
	var out RoleCredentials
	if err := c.do(ctx, http.MethodPost, "/api/instances/"+instanceID+"/roles", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) DeleteRole(ctx context.Context, instanceID, roleID string) error {
	return c.do(ctx, http.MethodDelete, "/api/instances/"+instanceID+"/roles/"+roleID, nil, nil)
}

// ---- IP rules ----

type IPRule struct {
	ID          int64   `json:"id"`
	InstanceID  int64   `json:"instanceId"`
	RoleID      *int64  `json:"roleId"`
	RoleName    *string `json:"roleName"`
	Cidr        string  `json:"cidr"`
	Description *string `json:"description"`
}

type CreateIPRuleRequest struct {
	Cidr        string  `json:"cidr"`
	RoleID      *int64  `json:"roleId,omitempty"`
	Description *string `json:"description,omitempty"`
}

type CreateIPRuleResponse struct {
	Rule    IPRule  `json:"rule"`
	Warning *string `json:"warning"`
}

func (c *Client) ListIPRules(ctx context.Context, instanceID string) ([]IPRule, error) {
	var out []IPRule
	return out, c.do(ctx, http.MethodGet, "/api/instances/"+instanceID+"/ip-rules", nil, &out)
}

func (c *Client) CreateIPRule(ctx context.Context, instanceID string, req CreateIPRuleRequest) (*CreateIPRuleResponse, error) {
	var out CreateIPRuleResponse
	if err := c.do(ctx, http.MethodPost, "/api/instances/"+instanceID+"/ip-rules", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) DeleteIPRule(ctx context.Context, instanceID, ruleID string) error {
	return c.do(ctx, http.MethodDelete, "/api/instances/"+instanceID+"/ip-rules/"+ruleID, nil, nil)
}
