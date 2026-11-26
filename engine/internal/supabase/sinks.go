/*
2026 © Postgres.ai
*/

package supabase

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

const (
	defaultMailpitTimeout     = 10 * time.Second
	defaultInboxLimit         = 20
	maxInboxLimit             = 200
	maxMailpitResponseBytes   = 4 << 20
	maxMailpitErrorDrainBytes = 4096
	defaultCapturedQueryLimit = 50
	maxCapturedQueryLimit     = 1000
)

var (
	// Matches labeled OTP / verification codes (e.g. "code: 482910", "OTP is 123456").
	labeledOTPRegexp = regexp.MustCompile(
		`(?i)\b(?:otp|code|token|pin|passcode|verification(?:\s+code)?)\s*(?:is|:|=|-|\s)\s*([0-9]{6,8})\b`,
	)
	// Matches standalone 6-digit codes when not part of a longer number or hex/URL sequence.
	standaloneOTPRegexp = regexp.MustCompile(`(?:^|[\s>(\[:])([0-9]{6})(?:$|[\s<.,)\]])`)
	// Matches HTTP/HTTPS links in plain text or HTML attributes.
	urlRegexp = regexp.MustCompile(`https?://[^\s"'<>]+`)
	// Matches HTML tags to strip before plain OTP scanning.
	htmlTagRegexp = regexp.MustCompile(`<[^>]+>`)
)

// MailpitClient reads messages captured by a branch-local Mailpit server.
type MailpitClient struct {
	httpClient *http.Client
}

// NewMailpitClient creates a Mailpit HTTP API client with strict SSRF redirect validation.
func NewMailpitClient(httpClient *http.Client) *MailpitClient {
	var clientCopy http.Client
	if httpClient != nil {
		clientCopy = *httpClient
	} else {
		clientCopy = http.Client{Timeout: defaultMailpitTimeout}
	}

	origCheckRedirect := clientCopy.CheckRedirect
	clientCopy.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if err := ValidateInternalServiceURL(req.URL.String()); err != nil {
			return fmt.Errorf("mailpit redirect blocked: %w", err)
		}

		if origCheckRedirect != nil {
			return origCheckRedirect(req, via)
		}

		return nil
	}

	return &MailpitClient{httpClient: &clientCopy}
}

type mailpitAddressPayload struct {
	Name    string `json:"Name"`
	Address string `json:"Address"`
}

type mailpitSummaryMessage struct {
	ID        string                  `json:"ID"`
	MessageID string                  `json:"MessageID"`
	From      mailpitAddressPayload   `json:"From"`
	To        []mailpitAddressPayload `json:"To"`
	Subject   string                  `json:"Subject"`
	Snippet   string                  `json:"Snippet"`
	Created   time.Time               `json:"Created"`
}

type mailpitMessagesResponse struct {
	Total    int                     `json:"total"`
	Count    int                     `json:"count"`
	Messages []mailpitSummaryMessage `json:"messages"`
}

type mailpitMessageDetail struct {
	ID        string                  `json:"ID"`
	MessageID string                  `json:"MessageID"`
	From      mailpitAddressPayload   `json:"From"`
	To        []mailpitAddressPayload `json:"To"`
	Subject   string                  `json:"Subject"`
	Text      string                  `json:"Text"`
	HTML      string                  `json:"HTML"`
	Created   time.Time               `json:"Date"`
}

// GetInbox fetches messages from Mailpit and extracts OTP codes and magic/verification links.
func GetInbox(mailpitURL string, limit int, latestOnly bool) ([]models.MailpitMessage, error) {
	return NewMailpitClient(nil).GetInboxContext(context.Background(), mailpitURL, limit, latestOnly)
}

// GetInboxContext fetches messages from Mailpit using the provided context.
// It validates that mailpitURL targets an allowed loopback or managed Docker service host
// and never echoes upstream error bodies in returned errors.
func (c *MailpitClient) GetInboxContext(
	ctx context.Context,
	mailpitURL string,
	limit int,
	latestOnly bool,
) ([]models.MailpitMessage, error) {
	base := strings.TrimRight(strings.TrimSpace(mailpitURL), "/")
	if base == "" {
		return nil, fmt.Errorf("mailpit url must not be empty")
	}

	if err := ValidateInternalServiceURL(base); err != nil {
		return nil, fmt.Errorf("invalid mailpit url: %w", err)
	}

	switch {
	case latestOnly:
		limit = 1
	case limit <= 0:
		limit = defaultInboxLimit
	case limit > maxInboxLimit:
		limit = maxInboxLimit
	}

	messagesEndpoint := mailpitAPIBase(base) + "/messages?limit=" + strconv.Itoa(limit)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, messagesEndpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("build mailpit request: %w", err)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("request mailpit inbox: %w", err)
	}

	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxMailpitErrorDrainBytes))

		return nil, fmt.Errorf("mailpit inbox returned status %d", resp.StatusCode)
	}

	var list mailpitMessagesResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxMailpitResponseBytes)).Decode(&list); err != nil {
		return nil, fmt.Errorf("decode mailpit inbox response: %w", err)
	}

	if latestOnly && len(list.Messages) > 1 {
		list.Messages = list.Messages[:1]
	}

	results := make([]models.MailpitMessage, 0, len(list.Messages))

	for _, summary := range list.Messages {
		msg := models.MailpitMessage{
			ID:        summary.ID,
			MessageID: summary.MessageID,
			From: models.MailpitAddress{
				Name:    summary.From.Name,
				Address: summary.From.Address,
			},
			To:      convertMailpitAddresses(summary.To),
			Subject: summary.Subject,
			Snippet: summary.Snippet,
			Created: summary.Created,
		}

		if detail, err := c.fetchMessageDetail(ctx, base, summary.ID); err == nil && detail != nil {
			msg.Text = detail.Text
			msg.HTML = detail.HTML

			if msg.Created.IsZero() && !detail.Created.IsZero() {
				msg.Created = detail.Created
			}
		}

		scanText := msg.Text
		if scanText == "" {
			scanText = msg.Snippet
		}

		msg.OTPCodes = ExtractOTPCodes(scanText, msg.HTML)
		msg.MagicLinks = ExtractMagicLinks(scanText, msg.HTML)

		results = append(results, msg)
	}

	return results, nil
}

func (c *MailpitClient) fetchMessageDetail(ctx context.Context, base, id string) (*mailpitMessageDetail, error) {
	if strings.TrimSpace(id) == "" {
		return nil, nil
	}

	endpoint := mailpitAPIBase(base) + "/message/" + url.PathEscape(id)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}

	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxMailpitErrorDrainBytes))

		return nil, fmt.Errorf("status %d", resp.StatusCode)
	}

	var detail mailpitMessageDetail
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxMailpitResponseBytes)).Decode(&detail); err != nil {
		return nil, err
	}

	return &detail, nil
}

func mailpitAPIBase(base string) string {
	trimmed := strings.TrimRight(base, "/")
	if strings.HasSuffix(trimmed, "/api/v1") {
		return trimmed
	}

	return trimmed + "/api/v1"
}

func convertMailpitAddresses(in []mailpitAddressPayload) []models.MailpitAddress {
	out := make([]models.MailpitAddress, 0, len(in))
	for _, a := range in {
		out = append(out, models.MailpitAddress{
			Name:    a.Name,
			Address: a.Address,
		})
	}

	return out
}

// ExtractOTPCodes extracts 6-to-8 digit one-time codes from plain text and HTML email bodies.
func ExtractOTPCodes(text, htmlBody string) []string {
	seen := make(map[string]struct{})

	var codes []string

	add := func(code string) {
		if code == "" {
			return
		}

		if _, exists := seen[code]; exists {
			return
		}

		seen[code] = struct{}{}

		codes = append(codes, code)
	}

	plainFromHTML := html.UnescapeString(htmlTagRegexp.ReplaceAllString(htmlBody, " "))
	sources := []string{text, plainFromHTML}

	for _, src := range sources {
		for _, m := range labeledOTPRegexp.FindAllStringSubmatch(src, -1) {
			if len(m) > 1 {
				add(m[1])
			}
		}
	}

	if len(codes) == 0 {
		for _, src := range sources {
			cleaned := urlRegexp.ReplaceAllString(src, " ")
			for _, m := range standaloneOTPRegexp.FindAllStringSubmatch(cleaned, -1) {
				if len(m) > 1 {
					add(m[1])
				}
			}
		}
	}

	return codes
}

// ExtractMagicLinks extracts Supabase auth verification, recovery, invite, and magic links.
func ExtractMagicLinks(text, htmlBody string) []string {
	seen := make(map[string]struct{})

	var links []string

	add := func(raw string) {
		cleaned := strings.TrimRight(html.UnescapeString(strings.TrimSpace(raw)), ".,);]")
		if cleaned == "" {
			return
		}

		if !isLikelyAuthLink(cleaned) {
			return
		}

		if _, exists := seen[cleaned]; exists {
			return
		}

		seen[cleaned] = struct{}{}

		links = append(links, cleaned)
	}

	for _, src := range []string{text, htmlBody} {
		for _, match := range urlRegexp.FindAllString(src, -1) {
			add(match)
		}
	}

	return links
}

func isLikelyAuthLink(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return false
	}

	lowerPath := strings.ToLower(u.Path)
	lowerQuery := strings.ToLower(u.RawQuery)

	if strings.Contains(lowerPath, "/auth/v1/verify") ||
		strings.Contains(lowerPath, "/verify") ||
		strings.Contains(lowerPath, "/magic") ||
		strings.Contains(lowerPath, "/confirm") ||
		strings.Contains(lowerPath, "/callback") {
		return true
	}

	q := u.Query()
	for _, key := range []string{"token", "token_hash", "code", "access_token"} {
		if q.Get(key) != "" {
			return true
		}
	}

	return strings.Contains(lowerQuery, "type=magiclink") ||
		strings.Contains(lowerQuery, "type=signup") ||
		strings.Contains(lowerQuery, "type=recovery") ||
		strings.Contains(lowerQuery, "type=invite") ||
		strings.Contains(lowerQuery, "type=email_change")
}

// BuildSafeSinkSQL generates idempotent lowercase SQL that installs branch-local interception
// stubs for pg_net (net.http_post, net.http_get, net.http_delete) and Supabase database webhooks
// (supabase_functions.http_request). Every security definer function pins search_path to
// pg_catalog, dblab_sinks. Outbound calls are blocked by default and logged into
// dblab_sinks.captured_http_requests.
func BuildSafeSinkSQL(allowHosts ...string) string {
	var allowInsert strings.Builder

	for _, h := range allowHosts {
		trimmed := strings.ToLower(strings.TrimSpace(h))
		if trimmed == "" {
			continue
		}

		escaped, err := escapeSQLStringLiteral(trimmed)
		if err != nil {
			continue
		}

		fmt.Fprintf(
			&allowInsert,
			"insert into dblab_sinks.allowed_hosts (host) values ('%s') on conflict (host) do nothing;\n",
			escaped,
		)
	}

	return fmt.Sprintf(`create schema if not exists dblab_sinks;

create table if not exists dblab_sinks.captured_http_requests (
    id bigserial primary key,
    captured_at timestamptz not null default now(),
    source text not null,
    method text not null,
    url text not null,
    headers jsonb not null default '{}'::jsonb,
    body text,
    blocked boolean not null default true,
    reason text not null default 'blocked by dblab safe side-effect sink'
);

create table if not exists dblab_sinks.allowed_hosts (
    host text primary key
);
%s
create or replace function dblab_sinks.record_http_request(
    p_source text,
    p_method text,
    p_url text,
    p_headers jsonb default '{}'::jsonb,
    p_body text default null,
    p_reason text default 'blocked by dblab safe side-effect sink'
)
returns bigint
language plpgsql
security definer
set search_path = pg_catalog, dblab_sinks
as $$
declare
    v_id bigint;
begin
    insert into dblab_sinks.captured_http_requests (
        source,
        method,
        url,
        headers,
        body,
        blocked,
        reason
    )
    values (
        coalesce(p_source, 'unknown'),
        upper(coalesce(p_method, 'POST')),
        coalesce(p_url, ''),
        coalesce(p_headers, '{}'::jsonb),
        p_body,
        true,
        coalesce(p_reason, 'blocked by dblab safe side-effect sink')
    )
    returning id into v_id;

    return v_id;
end;
$$;

create schema if not exists net;

create or replace function net.http_post(
    url text,
    body jsonb default '{}'::jsonb,
    params jsonb default '{}'::jsonb,
    headers jsonb default '{}'::jsonb,
    timeout_milliseconds int default 5000
)
returns bigint
language plpgsql
security definer
set search_path = pg_catalog, dblab_sinks
as $$
begin
    return dblab_sinks.record_http_request(
        'pg_net',
        'POST',
        url,
        coalesce(headers, '{}'::jsonb),
        coalesce(body::text, ''),
        'blocked outbound pg_net http_post on branch'
    );
end;
$$;

create or replace function net.http_get(
    url text,
    params jsonb default '{}'::jsonb,
    headers jsonb default '{}'::jsonb,
    timeout_milliseconds int default 5000
)
returns bigint
language plpgsql
security definer
set search_path = pg_catalog, dblab_sinks
as $$
begin
    return dblab_sinks.record_http_request(
        'pg_net',
        'GET',
        url,
        coalesce(headers, '{}'::jsonb),
        coalesce(params::text, ''),
        'blocked outbound pg_net http_get on branch'
    );
end;
$$;

create or replace function net.http_delete(
    url text,
    params jsonb default '{}'::jsonb,
    headers jsonb default '{}'::jsonb,
    timeout_milliseconds int default 5000
)
returns bigint
language plpgsql
security definer
set search_path = pg_catalog, dblab_sinks
as $$
begin
    return dblab_sinks.record_http_request(
        'pg_net',
        'DELETE',
        url,
        coalesce(headers, '{}'::jsonb),
        coalesce(params::text, ''),
        'blocked outbound pg_net http_delete on branch'
    );
end;
$$;

create schema if not exists supabase_functions;

create or replace function supabase_functions.http_request()
returns trigger
language plpgsql
security definer
set search_path = pg_catalog, dblab_sinks
as $$
declare
    v_url text := coalesce(tg_argv[0], '');
    v_method text := coalesce(tg_argv[1], 'POST');
    v_headers jsonb := '{}'::jsonb;
    v_payload jsonb;
begin
    if tg_nargs >= 3 and tg_argv[2] is not null and tg_argv[2] <> '' then
        begin
            v_headers := tg_argv[2]::jsonb;
        exception when others then
            v_headers := jsonb_build_object('raw', tg_argv[2]);
        end;
    end if;

    v_payload := jsonb_build_object(
        'type', tg_op,
        'table', tg_table_name,
        'schema', tg_table_schema,
        'record', case when tg_op in ('INSERT', 'UPDATE') then to_jsonb(new) else null end,
        'old_record', case when tg_op in ('UPDATE', 'DELETE') then to_jsonb(old) else null end
    );

    perform dblab_sinks.record_http_request(
        'supabase_functions',
        v_method,
        v_url,
        v_headers,
        v_payload::text,
        'blocked outbound supabase webhook on branch'
    );

    if tg_op = 'DELETE' then
        return old;
    end if;

    return new;
end;
$$;
`, allowInsert.String())
}

// QueryCapturedSideEffectsSQL returns lowercase SQL to inspect blocked outbound calls.
func QueryCapturedSideEffectsSQL(limit int) string {
	switch {
	case limit <= 0:
		limit = defaultCapturedQueryLimit
	case limit > maxCapturedQueryLimit:
		limit = maxCapturedQueryLimit
	}

	return fmt.Sprintf(
		"select id, captured_at, source, method, url, headers, body, blocked, reason "+
			"from dblab_sinks.captured_http_requests order by id desc limit %d;",
		limit,
	)
}
