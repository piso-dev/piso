package umami

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// maxBody bounds a response. Every reply this client reads is a small JSON
// document; anything larger is a proxy or an error page, not an API answer.
const maxBody = 8 << 20

// ErrUnconfirmed marks a call whose outcome is not known: the request may have
// reached Umami and been applied. A caller must not retry one of these blindly,
// because a second attempt could act twice.
var ErrUnconfirmed = errors.New("the request was not confirmed; Umami may have applied it")

// ErrNotFound reports that Umami has no record with the requested id.
var ErrNotFound = errors.New("not found")

// APIError is a structured upstream failure. It carries the call, Umami's error
// message, and the HTTP status; it never carries the API key, the request
// headers, or a raw response body.
type APIError struct {
	Method  string
	Path    string
	Status  int
	Message string
}

func (e *APIError) Error() string {
	where := e.Method + " " + e.Path
	if e.Status != 0 {
		return fmt.Sprintf("umami %s failed (HTTP %d): %s", where, e.Status, e.Message)
	}
	return fmt.Sprintf("umami %s failed: %s", where, e.Message)
}

// IsNotFound reports whether an error means Umami has no such record.
func IsNotFound(err error) bool {
	if errors.Is(err, ErrNotFound) {
		return true
	}
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound
}

// IsIDInUse reports whether a create failed because the pinned id is already
// used. Umami answers 400 "ID already in use." for a duplicate id.
func IsIDInUse(err error) bool {
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusBadRequest {
		return false
	}
	d := strings.ToLower(apiErr.Message)
	return strings.Contains(d, "already in use") || strings.Contains(d, "already exists")
}

// redact removes a credential from an upstream message. Umami answers with
// structured errors rather than echoing headers, but a message that repeats the
// key must not reach the board.
func redact(message, key string) string {
	if key == "" {
		return message
	}
	return strings.ReplaceAll(message, key, "[redacted]")
}

// umamiErrorMessage pulls a short message out of an error body. Umami's own
// shape nests it: {"error":{"message":"Unauthorized","code":...,"status":...}}.
// Some routes answer a flat {"message":"..."} or {"error":"..."}. A body that
// matches none of those, or is not JSON, becomes a generic message rather than
// echoing the body.
func umamiErrorMessage(raw []byte, key string) string {
	var envelope struct {
		Message string          `json:"message"`
		Error   json.RawMessage `json:"error"`
	}
	if json.Unmarshal(raw, &envelope) != nil {
		return "request was rejected"
	}
	if message := strings.TrimSpace(envelope.Message); message != "" {
		return redact(message, key)
	}
	if len(envelope.Error) > 0 {
		var plain string
		if json.Unmarshal(envelope.Error, &plain) == nil {
			if message := strings.TrimSpace(plain); message != "" {
				return redact(message, key)
			}
		}
		var nested struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(envelope.Error, &nested) == nil {
			if message := strings.TrimSpace(nested.Message); message != "" {
				return redact(message, key)
			}
		}
	}
	return "request was rejected"
}

// Website is one Umami website record. Only the fields the connector reads are
// kept; a response is never passed through raw.
type Website struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Domain    string `json:"domain"`
	ShareID   string `json:"shareId,omitempty"`
	TeamID    string `json:"teamId,omitempty"`
	CreatedAt string `json:"createdAt,omitempty"`
	UpdatedAt string `json:"updatedAt,omitempty"`
}

// WebsiteList is one page of websites.
type WebsiteList struct {
	Count int       `json:"count"`
	Data  []Website `json:"data"`
}

// Account is the read-only account probe.
type Account struct {
	ID       string `json:"id"`
	Username string `json:"username"`
	Role     string `json:"role,omitempty"`
	TeamID   string `json:"teamId,omitempty"`
}

// Stats is the summary for a bounded range.
type Stats struct {
	Pageviews int `json:"pageviews"`
	Visitors  int `json:"visitors"`
	Visits    int `json:"visits"`
	Bounces   int `json:"bounces"`
	TotalTime int `json:"totaltime"`
}

// Pageviews is one point of the time series.
type Pageviews struct {
	X string `json:"x"`
	Y int    `json:"y"`
}

// Metric is one row of a metrics report.
type Metric struct {
	X string `json:"x"`
	Y int    `json:"y"`
}

// Active is the realtime visitor count.
type Active struct {
	Visitors int `json:"visitors"`
}

// DateRange is the earliest and latest recorded dates.
type DateRange struct {
	StartDate string `json:"startDate"`
	EndDate   string `json:"endDate"`
}

// Verify checks that a saved connection's key is live. It is the read-only
// probe the dashboard uses on a saved connection: GET /api/me, falling back to
// a one-row website list on instances that do not serve the account endpoint.
func Verify(ctx context.Context, client *http.Client, cfg Config, key string) (Account, error) {
	account, err := GetAccount(ctx, client, cfg, key)
	if err == nil {
		return account, nil
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) && (apiErr.Status == http.StatusNotFound || apiErr.Status == http.StatusMethodNotAllowed) {
		if _, lerr := ListWebsites(ctx, client, cfg, key, WebsiteQuery{PageSize: 1}); lerr == nil {
			return Account{}, nil
		}
	}
	return Account{}, err
}

// GetAccount reads the authenticated account.
func GetAccount(ctx context.Context, client *http.Client, cfg Config, key string) (Account, error) {
	norm, err := cfg.Normalize()
	if err != nil {
		return Account{}, err
	}
	raw, err := call(ctx, client, norm, key, http.MethodGet, "/me", nil, nil)
	if err != nil {
		return Account{}, err
	}
	var out Account
	if err := json.Unmarshal(raw, &out); err != nil {
		return Account{}, &APIError{Method: http.MethodGet, Path: "/me", Message: "response was not the expected JSON"}
	}
	return out, nil
}

// WebsiteQuery bounds a website list. PageSize is capped by the caller.
type WebsiteQuery struct {
	Page         int
	PageSize     int
	Search       string
	IncludeTeams bool
}

// ListWebsites lists the websites on the account.
func ListWebsites(ctx context.Context, client *http.Client, cfg Config, key string, q WebsiteQuery) (WebsiteList, error) {
	norm, err := cfg.Normalize()
	if err != nil {
		return WebsiteList{}, err
	}
	query := url.Values{}
	if q.Page > 0 {
		query.Set("page", fmt.Sprint(q.Page))
	}
	if q.PageSize > 0 {
		query.Set("pageSize", fmt.Sprint(q.PageSize))
	}
	if q.Search != "" {
		query.Set("search", q.Search)
	}
	if q.IncludeTeams {
		query.Set("includeTeams", "true")
	}
	raw, err := call(ctx, client, norm, key, http.MethodGet, "/websites", query, nil)
	if err != nil {
		return WebsiteList{}, err
	}
	var out WebsiteList
	if err := json.Unmarshal(raw, &out); err != nil {
		return WebsiteList{}, &APIError{Method: http.MethodGet, Path: "/websites", Message: "response was not the expected JSON"}
	}
	if out.Data == nil {
		out.Data = []Website{}
	}
	return out, nil
}

// GetWebsite reads one website by id. A missing website is ErrNotFound.
func GetWebsite(ctx context.Context, client *http.Client, cfg Config, key, id string) (Website, error) {
	norm, err := cfg.Normalize()
	if err != nil {
		return Website{}, err
	}
	websiteID, err := NormalizeID(id)
	if err != nil {
		return Website{}, err
	}
	path := "/websites/" + url.PathEscape(websiteID)
	raw, err := call(ctx, client, norm, key, http.MethodGet, path, nil, nil)
	if err != nil {
		return Website{}, err
	}
	var out Website
	if err := json.Unmarshal(raw, &out); err != nil {
		return Website{}, &APIError{Method: http.MethodGet, Path: path, Message: "response was not the expected JSON"}
	}
	// Umami answers 200 with a body of null when the id is unknown, so an empty
	// record is the not-found signal; the HTTP status is not. Without this, the
	// error body is read as an existing website and the find-or-create conflicts.
	if strings.TrimSpace(out.ID) == "" {
		return Website{}, ErrNotFound
	}
	return out, nil
}

// CreateWebsite adds a website. The id is used exactly as given when it is set;
// Umami answers 400 "ID already in use." for a duplicate, so a create is not
// idempotent on id and the caller must find before it creates.
func CreateWebsite(ctx context.Context, client *http.Client, cfg Config, key string, in WebsiteInput) (Website, error) {
	norm, err := cfg.Normalize()
	if err != nil {
		return Website{}, err
	}
	body := map[string]string{"name": strings.TrimSpace(in.Name), "domain": strings.TrimSpace(in.Domain)}
	if in.ID != "" {
		id, err := NormalizeID(in.ID)
		if err != nil {
			return Website{}, err
		}
		body["id"] = id
	}
	if in.ShareID != "" {
		body["shareId"] = strings.TrimSpace(in.ShareID)
	}
	if in.TeamID != "" {
		body["teamId"] = strings.TrimSpace(in.TeamID)
	}
	raw, err := call(ctx, client, norm, key, http.MethodPost, "/websites", nil, body)
	if err != nil {
		return Website{}, err
	}
	var out Website
	if err := json.Unmarshal(raw, &out); err != nil {
		return Website{}, &APIError{Method: http.MethodPost, Path: "/websites", Message: "response was not the expected JSON"}
	}
	return out, nil
}

// WebsiteInput is the create payload. ID is pinned by the caller so a plan step
// can reference a constant id.
type WebsiteInput struct {
	ID      string `json:"id,omitempty"`
	Name    string `json:"name"`
	Domain  string `json:"domain"`
	ShareID string `json:"shareId,omitempty"`
	TeamID  string `json:"teamId,omitempty"`
}

// UpdateWebsite changes a website's name, domain or share id.
func UpdateWebsite(ctx context.Context, client *http.Client, cfg Config, key, id string, in WebsiteUpdate) (Website, error) {
	norm, err := cfg.Normalize()
	if err != nil {
		return Website{}, err
	}
	websiteID, err := NormalizeID(id)
	if err != nil {
		return Website{}, err
	}
	body := map[string]string{}
	if in.Name != "" {
		body["name"] = strings.TrimSpace(in.Name)
	}
	if in.Domain != "" {
		body["domain"] = strings.TrimSpace(in.Domain)
	}
	if in.ShareID != "" {
		body["shareId"] = strings.TrimSpace(in.ShareID)
	}
	path := "/websites/" + url.PathEscape(websiteID)
	raw, err := call(ctx, client, norm, key, http.MethodPost, path, nil, body)
	if err != nil {
		return Website{}, err
	}
	var out Website
	if err := json.Unmarshal(raw, &out); err != nil {
		return Website{}, &APIError{Method: http.MethodPost, Path: path, Message: "response was not the expected JSON"}
	}
	return out, nil
}

// WebsiteUpdate is the update payload. Empty fields are left unchanged.
type WebsiteUpdate struct {
	Name    string `json:"name,omitempty"`
	Domain  string `json:"domain,omitempty"`
	ShareID string `json:"shareId,omitempty"`
}

// CreateShare adds a share link to a website.
func CreateShare(ctx context.Context, client *http.Client, cfg Config, key, id string, in ShareInput) (Share, error) {
	norm, err := cfg.Normalize()
	if err != nil {
		return Share{}, err
	}
	websiteID, err := NormalizeID(id)
	if err != nil {
		return Share{}, err
	}
	body := map[string]string{"name": strings.TrimSpace(in.Name)}
	if in.ShareID != "" {
		body["shareId"] = strings.TrimSpace(in.ShareID)
	}
	path := "/websites/" + url.PathEscape(websiteID) + "/shares"
	raw, err := call(ctx, client, norm, key, http.MethodPost, path, nil, body)
	if err != nil {
		return Share{}, err
	}
	var out Share
	if err := json.Unmarshal(raw, &out); err != nil {
		return Share{}, &APIError{Method: http.MethodPost, Path: path, Message: "response was not the expected JSON"}
	}
	return out, nil
}

// ShareInput is the share-create payload.
type ShareInput struct {
	Name    string `json:"name"`
	ShareID string `json:"shareId,omitempty"`
}

// Share is one share link.
type Share struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	ShareID string `json:"shareId,omitempty"`
}

// ResetWebsite clears a website's analytics data.
func ResetWebsite(ctx context.Context, client *http.Client, cfg Config, key, id string) error {
	norm, err := cfg.Normalize()
	if err != nil {
		return err
	}
	websiteID, err := NormalizeID(id)
	if err != nil {
		return err
	}
	_, err = call(ctx, client, norm, key, http.MethodPost, "/websites/"+url.PathEscape(websiteID)+"/reset", nil, nil)
	return err
}

// DeleteWebsite removes a website.
func DeleteWebsite(ctx context.Context, client *http.Client, cfg Config, key, id string) error {
	norm, err := cfg.Normalize()
	if err != nil {
		return err
	}
	websiteID, err := NormalizeID(id)
	if err != nil {
		return err
	}
	_, err = call(ctx, client, norm, key, http.MethodDelete, "/websites/"+url.PathEscape(websiteID), nil, nil)
	return err
}

// TransferWebsite moves a website to another user or team.
func TransferWebsite(ctx context.Context, client *http.Client, cfg Config, key, id string, in TransferInput) error {
	norm, err := cfg.Normalize()
	if err != nil {
		return err
	}
	websiteID, err := NormalizeID(id)
	if err != nil {
		return err
	}
	body := map[string]string{}
	if in.UserID != "" {
		body["userId"] = strings.TrimSpace(in.UserID)
	}
	if in.TeamID != "" {
		body["teamId"] = strings.TrimSpace(in.TeamID)
	}
	_, err = call(ctx, client, norm, key, http.MethodPost, "/websites/"+url.PathEscape(websiteID)+"/transfer", nil, body)
	return err
}

// TransferInput is the transfer payload. Exactly one of UserID and TeamID is
// set by the caller.
type TransferInput struct {
	UserID string `json:"userId,omitempty"`
	TeamID string `json:"teamId,omitempty"`
}

// Range is a bounded analytics range. Callers pass either a period or a raw
// startAt/endAt pair; the gateway caps a raw range before it is sent.
type Range struct {
	Period  string
	StartAt int64
	EndAt   int64
}

func (r Range) values() url.Values {
	q := url.Values{}
	if r.Period != "" {
		q.Set("period", r.Period)
		return q
	}
	if r.StartAt > 0 {
		q.Set("startAt", fmt.Sprint(r.StartAt))
	}
	if r.EndAt > 0 {
		q.Set("endAt", fmt.Sprint(r.EndAt))
	}
	return q
}

// GetStats reads the summary for a bounded range.
func GetStats(ctx context.Context, client *http.Client, cfg Config, key, id string, r Range) (Stats, error) {
	norm, err := cfg.Normalize()
	if err != nil {
		return Stats{}, err
	}
	websiteID, err := NormalizeID(id)
	if err != nil {
		return Stats{}, err
	}
	path := "/websites/" + url.PathEscape(websiteID) + "/stats"
	raw, err := call(ctx, client, norm, key, http.MethodGet, path, r.values(), nil)
	if err != nil {
		return Stats{}, err
	}
	var out Stats
	if err := json.Unmarshal(raw, &out); err != nil {
		return Stats{}, &APIError{Method: http.MethodGet, Path: path, Message: "response was not the expected JSON"}
	}
	return out, nil
}

// GetPageviews reads the time series for a bounded range.
func GetPageviews(ctx context.Context, client *http.Client, cfg Config, key, id string, r Range, unit string) ([]Pageviews, error) {
	norm, err := cfg.Normalize()
	if err != nil {
		return nil, err
	}
	websiteID, err := NormalizeID(id)
	if err != nil {
		return nil, err
	}
	query := r.values()
	if unit != "" {
		query.Set("unit", unit)
	}
	path := "/websites/" + url.PathEscape(websiteID) + "/pageviews"
	raw, err := call(ctx, client, norm, key, http.MethodGet, path, query, nil)
	if err != nil {
		return nil, err
	}
	var out []Pageviews
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, &APIError{Method: http.MethodGet, Path: path, Message: "response was not the expected JSON"}
	}
	if out == nil {
		out = []Pageviews{}
	}
	return out, nil
}

// GetMetrics reads a metrics report for a bounded range.
func GetMetrics(ctx context.Context, client *http.Client, cfg Config, key, id, metricType string, r Range, limit int) ([]Metric, error) {
	norm, err := cfg.Normalize()
	if err != nil {
		return nil, err
	}
	websiteID, err := NormalizeID(id)
	if err != nil {
		return nil, err
	}
	query := r.values()
	query.Set("type", metricType)
	if limit > 0 {
		query.Set("limit", fmt.Sprint(limit))
	}
	path := "/websites/" + url.PathEscape(websiteID) + "/metrics"
	raw, err := call(ctx, client, norm, key, http.MethodGet, path, query, nil)
	if err != nil {
		return nil, err
	}
	var out []Metric
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, &APIError{Method: http.MethodGet, Path: path, Message: "response was not the expected JSON"}
	}
	if out == nil {
		out = []Metric{}
	}
	return out, nil
}

// GetActive reads the realtime visitor count.
func GetActive(ctx context.Context, client *http.Client, cfg Config, key, id string) (Active, error) {
	norm, err := cfg.Normalize()
	if err != nil {
		return Active{}, err
	}
	websiteID, err := NormalizeID(id)
	if err != nil {
		return Active{}, err
	}
	path := "/websites/" + url.PathEscape(websiteID) + "/active"
	raw, err := call(ctx, client, norm, key, http.MethodGet, path, nil, nil)
	if err != nil {
		return Active{}, err
	}
	var out Active
	if err := json.Unmarshal(raw, &out); err != nil {
		return Active{}, &APIError{Method: http.MethodGet, Path: path, Message: "response was not the expected JSON"}
	}
	return out, nil
}

// GetDateRange reads the earliest and latest recorded dates.
func GetDateRange(ctx context.Context, client *http.Client, cfg Config, key, id string) (DateRange, error) {
	norm, err := cfg.Normalize()
	if err != nil {
		return DateRange{}, err
	}
	websiteID, err := NormalizeID(id)
	if err != nil {
		return DateRange{}, err
	}
	path := "/websites/" + url.PathEscape(websiteID) + "/daterange"
	raw, err := call(ctx, client, norm, key, http.MethodGet, path, nil, nil)
	if err != nil {
		return DateRange{}, err
	}
	var out DateRange
	if err := json.Unmarshal(raw, &out); err != nil {
		return DateRange{}, &APIError{Method: http.MethodGet, Path: path, Message: "response was not the expected JSON"}
	}
	return out, nil
}

// ---- Phase 1: extra website reads -----------------------------------------

// Value is one distinct value of a filter field.
type Value struct {
	Value string `json:"value"`
}

// GetValues reads the distinct values of one filter field for a bounded range.
// type names a filter column, for example path, browser or country.
func GetValues(ctx context.Context, client *http.Client, cfg Config, key, id, valueType string, r Range, limit int) ([]Value, error) {
	norm, err := cfg.Normalize()
	if err != nil {
		return nil, err
	}
	websiteID, err := NormalizeID(id)
	if err != nil {
		return nil, err
	}
	query := r.values()
	query.Set("type", valueType)
	path := "/websites/" + url.PathEscape(websiteID) + "/values"
	raw, err := call(ctx, client, norm, key, http.MethodGet, path, query, nil)
	if err != nil {
		return nil, err
	}
	var out []Value
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, &APIError{Method: http.MethodGet, Path: path, Message: "response was not the expected JSON"}
	}
	if out == nil {
		out = []Value{}
	}
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// GetEvents reads the event rows for a bounded range. The row shape is Umami's
// own; the caller bounds the count.
func GetEvents(ctx context.Context, client *http.Client, cfg Config, key, id string, r Range, limit int) ([]map[string]any, error) {
	return getRows(ctx, client, cfg, key, id, "events", r, limit)
}

// GetSessions reads the session rows for a bounded range.
func GetSessions(ctx context.Context, client *http.Client, cfg Config, key, id string, r Range, limit int) ([]map[string]any, error) {
	return getRows(ctx, client, cfg, key, id, "sessions", r, limit)
}

func getRows(ctx context.Context, client *http.Client, cfg Config, key, id, section string, r Range, limit int) ([]map[string]any, error) {
	norm, err := cfg.Normalize()
	if err != nil {
		return nil, err
	}
	websiteID, err := NormalizeID(id)
	if err != nil {
		return nil, err
	}
	query := r.values()
	if limit > 0 {
		query.Set("pageSize", fmt.Sprint(limit))
	}
	path := "/websites/" + url.PathEscape(websiteID) + "/" + section
	raw, err := call(ctx, client, norm, key, http.MethodGet, path, query, nil)
	if err != nil {
		return nil, err
	}
	var out []map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, &APIError{Method: http.MethodGet, Path: path, Message: "response was not the expected JSON"}
	}
	if out == nil {
		out = []map[string]any{}
	}
	return out, nil
}

// GetRealtime reads the realtime report for one website. Umami bounds the
// window to the last 30 minutes, so there is no range argument.
func GetRealtime(ctx context.Context, client *http.Client, cfg Config, key, id, timezone string) (json.RawMessage, error) {
	norm, err := cfg.Normalize()
	if err != nil {
		return nil, err
	}
	websiteID, err := NormalizeID(id)
	if err != nil {
		return nil, err
	}
	query := url.Values{}
	if strings.TrimSpace(timezone) != "" {
		query.Set("timezone", strings.TrimSpace(timezone))
	}
	path := "/realtime/" + url.PathEscape(websiteID)
	return call(ctx, client, norm, key, http.MethodGet, path, query, nil)
}

// ---- Phase 2: links --------------------------------------------------------

// Link is one tracked short link.
type Link struct {
	ID        string `json:"id"`
	UserID    string `json:"userId,omitempty"`
	CreatedAt string `json:"createdAt,omitempty"`
	Name      string `json:"name"`
	TeamID    string `json:"teamId,omitempty"`
	URL       string `json:"url"`
	Slug      string `json:"slug"`
}

// LinkList is one page of links.
type LinkList struct {
	Count int    `json:"count"`
	Data  []Link `json:"data"`
}

// LinkQuery bounds a link list.
type LinkQuery struct {
	Page     int
	PageSize int
	Search   string
}

// LinkInput is the link-create payload.
type LinkInput struct {
	ID     string
	Name   string
	URL    string
	Slug   string
	TeamID string
}

// LinkUpdate is the link-update payload.
type LinkUpdate struct {
	Name string
	URL  string
	Slug string
}

// LinkShare is one public share of a link.
type LinkShare struct {
	ID   string `json:"id"`
	Slug string `json:"slug"`
	Name string `json:"name"`
}

// ListLinks lists the links on the account.
func ListLinks(ctx context.Context, client *http.Client, cfg Config, key string, q LinkQuery) (LinkList, error) {
	norm, err := cfg.Normalize()
	if err != nil {
		return LinkList{}, err
	}
	query := url.Values{}
	if q.Page > 0 {
		query.Set("page", fmt.Sprint(q.Page))
	}
	if q.PageSize > 0 {
		query.Set("pageSize", fmt.Sprint(q.PageSize))
	}
	if strings.TrimSpace(q.Search) != "" {
		query.Set("search", strings.TrimSpace(q.Search))
	}
	raw, err := call(ctx, client, norm, key, http.MethodGet, "/links", query, nil)
	if err != nil {
		return LinkList{}, err
	}
	var out LinkList
	if err := json.Unmarshal(raw, &out); err != nil || out.Data == nil {
		var arr []Link
		if aerr := json.Unmarshal(raw, &arr); aerr == nil {
			out = LinkList{Data: arr, Count: len(arr)}
		} else if err != nil {
			return LinkList{}, &APIError{Method: http.MethodGet, Path: "/links", Message: "response was not the expected JSON"}
		}
	}
	if out.Data == nil {
		out.Data = []Link{}
	}
	return out, nil
}

// GetLink reads one link by id.
func GetLink(ctx context.Context, client *http.Client, cfg Config, key, id string) (Link, error) {
	norm, err := cfg.Normalize()
	if err != nil {
		return Link{}, err
	}
	linkID, err := NormalizeID(id)
	if err != nil {
		return Link{}, err
	}
	path := "/links/" + url.PathEscape(linkID)
	raw, err := call(ctx, client, norm, key, http.MethodGet, path, nil, nil)
	if err != nil {
		return Link{}, err
	}
	var out Link
	if err := json.Unmarshal(raw, &out); err != nil {
		return Link{}, &APIError{Method: http.MethodGet, Path: path, Message: "response was not the expected JSON"}
	}
	// As with GetWebsite, Umami answers 200 with a body of null for an unknown
	// link id, so an empty record means not-found.
	if strings.TrimSpace(out.ID) == "" {
		return Link{}, ErrNotFound
	}
	return out, nil
}

// CreateLink adds a link. The id is used as given when set; a duplicate id is
// refused, so the caller finds before it creates.
func CreateLink(ctx context.Context, client *http.Client, cfg Config, key string, in LinkInput) (Link, error) {
	norm, err := cfg.Normalize()
	if err != nil {
		return Link{}, err
	}
	body := map[string]any{
		"name": strings.TrimSpace(in.Name),
		"url":  strings.TrimSpace(in.URL),
		"slug": strings.TrimSpace(in.Slug),
	}
	if in.ID != "" {
		id, err := NormalizeID(in.ID)
		if err != nil {
			return Link{}, err
		}
		body["id"] = id
	}
	if strings.TrimSpace(in.TeamID) != "" {
		body["teamId"] = strings.TrimSpace(in.TeamID)
	}
	raw, err := call(ctx, client, norm, key, http.MethodPost, "/links", nil, body)
	if err != nil {
		return Link{}, err
	}
	var out Link
	if err := json.Unmarshal(raw, &out); err != nil {
		return Link{}, &APIError{Method: http.MethodPost, Path: "/links", Message: "response was not the expected JSON"}
	}
	return out, nil
}

// UpdateLink changes a link's name, url or slug.
func UpdateLink(ctx context.Context, client *http.Client, cfg Config, key, id string, in LinkUpdate) (Link, error) {
	norm, err := cfg.Normalize()
	if err != nil {
		return Link{}, err
	}
	linkID, err := NormalizeID(id)
	if err != nil {
		return Link{}, err
	}
	body := map[string]any{}
	if strings.TrimSpace(in.Name) != "" {
		body["name"] = strings.TrimSpace(in.Name)
	}
	if strings.TrimSpace(in.URL) != "" {
		body["url"] = strings.TrimSpace(in.URL)
	}
	if strings.TrimSpace(in.Slug) != "" {
		body["slug"] = strings.TrimSpace(in.Slug)
	}
	path := "/links/" + url.PathEscape(linkID)
	raw, err := call(ctx, client, norm, key, http.MethodPost, path, nil, body)
	if err != nil {
		return Link{}, err
	}
	var out Link
	if err := json.Unmarshal(raw, &out); err != nil {
		return Link{}, &APIError{Method: http.MethodPost, Path: path, Message: "response was not the expected JSON"}
	}
	return out, nil
}

// DeleteLink removes one link.
func DeleteLink(ctx context.Context, client *http.Client, cfg Config, key, id string) error {
	norm, err := cfg.Normalize()
	if err != nil {
		return err
	}
	linkID, err := NormalizeID(id)
	if err != nil {
		return err
	}
	_, err = call(ctx, client, norm, key, http.MethodDelete, "/links/"+url.PathEscape(linkID), nil, nil)
	return err
}

// CreateLinkShare adds a public share to a link.
func CreateLinkShare(ctx context.Context, client *http.Client, cfg Config, key, id, name string) (LinkShare, error) {
	norm, err := cfg.Normalize()
	if err != nil {
		return LinkShare{}, err
	}
	linkID, err := NormalizeID(id)
	if err != nil {
		return LinkShare{}, err
	}
	body := map[string]any{"name": strings.TrimSpace(name)}
	path := "/links/" + url.PathEscape(linkID) + "/shares"
	raw, err := call(ctx, client, norm, key, http.MethodPost, path, nil, body)
	if err != nil {
		return LinkShare{}, err
	}
	var out LinkShare
	if err := json.Unmarshal(raw, &out); err != nil {
		return LinkShare{}, &APIError{Method: http.MethodPost, Path: path, Message: "response was not the expected JSON"}
	}
	return out, nil
}

// GetLinkCharts reads the visitor charts for up to 20 links over a raw range.
// The charts route takes startAt/endAt only, not a period.
func GetLinkCharts(ctx context.Context, client *http.Client, cfg Config, key string, ids []string, startAt, endAt int64) (json.RawMessage, error) {
	norm, err := cfg.Normalize()
	if err != nil {
		return nil, err
	}
	clean := make([]string, 0, len(ids))
	for _, id := range ids {
		normalized, err := NormalizeID(id)
		if err != nil {
			return nil, err
		}
		clean = append(clean, normalized)
	}
	query := url.Values{"ids": {strings.Join(clean, ",")}}
	if startAt > 0 {
		query.Set("startAt", fmt.Sprint(startAt))
	}
	if endAt > 0 {
		query.Set("endAt", fmt.Sprint(endAt))
	}
	return call(ctx, client, norm, key, http.MethodGet, "/links/charts", query, nil)
}

// call performs one Umami request and returns its JSON body. The key is sent in
// the Authorization header and is never logged.
func call(ctx context.Context, client *http.Client, cfg Config, key, method, path string, query url.Values, body any) (json.RawMessage, error) {
	if client == nil {
		client = http.DefaultClient
	}
	if strings.TrimSpace(key) == "" {
		return nil, fmt.Errorf("umami API key is missing")
	}
	target := cfg.Endpoint() + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	var payload io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("could not build the Umami request")
		}
		payload = bytes.NewReader(raw)
	}
	pinned := *client
	pinned.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	req, err := http.NewRequestWithContext(ctx, method, target, payload)
	if err != nil {
		return nil, fmt.Errorf("could not build the Umami request")
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "piso-umami")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := pinned.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: Umami could not be reached", ErrUnconfirmed)
	}
	defer resp.Body.Close()
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if readErr != nil || len(raw) > maxBody {
		return nil, fmt.Errorf("%w: the Umami response could not be read", ErrUnconfirmed)
	}
	if resp.StatusCode >= 500 {
		return nil, fmt.Errorf("%w: Umami answered HTTP %d", ErrUnconfirmed, resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, &APIError{Method: method, Path: path, Status: resp.StatusCode, Message: umamiErrorMessage(raw, key)}
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return json.RawMessage("{}"), nil
	}
	if !json.Valid(raw) {
		return nil, &APIError{Method: method, Path: path, Status: resp.StatusCode, Message: "response was not valid JSON"}
	}
	return raw, nil
}
