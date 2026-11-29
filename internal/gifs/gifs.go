package gifs

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"followapi/internal/advanced"
	"followapi/internal/attachments"
	"followapi/internal/config"
	"followapi/internal/httpx"
	"followapi/internal/support"
)

const (
	defaultLimit = 24
	maxLimit     = 50
	maxGiphyOff  = 4999
	cacheTTL     = 10 * time.Minute
	maxCacheSize = 500
)

var gifIDRegex = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

type cacheEntry struct {
	payload   map[string]any
	expiresAt time.Time
}

type Service struct {
	cfg         config.Config
	advanced    *advanced.Service
	attachments *attachments.Service
	client      *http.Client

	mu    sync.RWMutex
	cache map[string]cacheEntry
}

func New(cfg config.Config, adv *advanced.Service, att *attachments.Service) *Service {
	return &Service{
		cfg:         cfg,
		advanced:    adv,
		attachments: att,
		client:      &http.Client{Timeout: 10 * time.Second},
		cache:       make(map[string]cacheEntry),
	}
}

type giphyImageRendition struct {
	URL    string `json:"url"`
	Width  string `json:"width"`
	Height string `json:"height"`
	Size   string `json:"size"`
}

type giphyGIFObject struct {
	ID     string                         `json:"id"`
	Title  string                         `json:"title"`
	Rating string                         `json:"rating"`
	Images map[string]giphyImageRendition `json:"images"`
}

type giphyListResponse struct {
	Data       []giphyGIFObject `json:"data"`
	Pagination struct {
		TotalCount int `json:"total_count"`
		Count      int `json:"count"`
		Offset     int `json:"offset"`
	} `json:"pagination"`
}

type giphySingleResponse struct {
	Data giphyGIFObject `json:"data"`
}

func unavailableErr() error {
	return &httpx.APIError{
		Status: http.StatusServiceUnavailable,
		Code:   "GIFS_UNAVAILABLE",
		Key:    "api.gifs.unavailable",
	}
}

func (s *Service) HandleSearch(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	u := httpx.UserFrom(ctx)
	if err := s.advanced.RequireFeature(ctx, u, "chat"); err != nil {
		httpx.HandleErr(w, r, err)
		return
	}
	if err := s.advanced.RequireFeature(ctx, u, "gifs"); err != nil {
		httpx.HandleErr(w, r, err)
		return
	}
	if s.cfg.GifAPIKey == "" {
		httpx.HandleErr(w, r, unavailableErr())
		return
	}

	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" {
		httpx.Success(w, map[string]any{"items": []map[string]any{}})
		return
	}
	limit := parseLimit(r.URL.Query().Get("limit"))
	offset := parseOffset(r.URL.Query().Get("pos"))
	loc := httpx.LocaleFrom(ctx)

	cacheKey := fmt.Sprintf("s|%s|%d|%d|%s", loc, limit, offset, strings.ToLower(q))
	if cached := s.getCached(cacheKey); cached != nil {
		httpx.Success(w, cached)
		return
	}

	params := url.Values{}
	params.Set("api_key", s.cfg.GifAPIKey)
	params.Set("q", q)
	params.Set("limit", strconv.Itoa(limit))
	params.Set("offset", strconv.Itoa(offset))
	params.Set("rating", "g")
	if loc == "ar" {
		params.Set("lang", "ar")
	}

	res, err := s.fetchList(ctx, "/search?"+params.Encode(), offset)
	if err != nil {
		httpx.HandleErr(w, r, err)
		return
	}
	s.setCached(cacheKey, res)
	httpx.Success(w, res)
}

func (s *Service) HandleTrending(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	u := httpx.UserFrom(ctx)
	if err := s.advanced.RequireFeature(ctx, u, "chat"); err != nil {
		httpx.HandleErr(w, r, err)
		return
	}
	if err := s.advanced.RequireFeature(ctx, u, "gifs"); err != nil {
		httpx.HandleErr(w, r, err)
		return
	}
	if s.cfg.GifAPIKey == "" {
		httpx.HandleErr(w, r, unavailableErr())
		return
	}

	limit := parseLimit(r.URL.Query().Get("limit"))
	offset := parseOffset(r.URL.Query().Get("pos"))
	loc := httpx.LocaleFrom(ctx)

	cacheKey := fmt.Sprintf("t|%s|%d|%d", loc, limit, offset)
	if cached := s.getCached(cacheKey); cached != nil {
		httpx.Success(w, cached)
		return
	}

	params := url.Values{}
	params.Set("api_key", s.cfg.GifAPIKey)
	params.Set("limit", strconv.Itoa(limit))
	params.Set("offset", strconv.Itoa(offset))
	params.Set("rating", "g")
	if loc == "ar" {
		params.Set("lang", "ar")
	}

	res, err := s.fetchList(ctx, "/trending?"+params.Encode(), offset)
	if err != nil {
		httpx.HandleErr(w, r, err)
		return
	}
	s.setCached(cacheKey, res)
	httpx.Success(w, res)
}

func (s *Service) HandleSendMessageGif(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	u := httpx.UserFrom(ctx)
	if err := s.advanced.RequireFeature(ctx, u, "chat"); err != nil {
		httpx.HandleErr(w, r, err)
		return
	}
	if err := s.advanced.RequireFeature(ctx, u, "gifs"); err != nil {
		httpx.HandleErr(w, r, err)
		return
	}
	msgID, err := httpx.URLInt64(r, "id")
	if err != nil {
		httpx.HandleErr(w, r, err)
		return
	}
	if _, err := s.attachments.CanUploadToMessage(ctx, u, msgID); err != nil {
		httpx.HandleErr(w, r, err)
		return
	}

	input, err := httpx.DecodeMap(r)
	if err != nil {
		httpx.HandleErr(w, r, err)
		return
	}
	gifID := strings.TrimSpace(strVal(input["gif_id"]))
	if !gifIDRegex.MatchString(gifID) {
		httpx.HandleErr(w, r, httpx.ErrValidation("gif_id", "api.gifs.invalid_id"))
		return
	}
	if s.cfg.GifAPIKey == "" {
		httpx.HandleErr(w, r, unavailableErr())
		return
	}

	params := url.Values{}
	params.Set("api_key", s.cfg.GifAPIKey)
	params.Set("rating", "g")
	endpoint := fmt.Sprintf("%s/%s?%s", s.baseURL(), url.PathEscape(gifID), params.Encode())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		httpx.HandleErr(w, r, unavailableErr())
		return
	}
	resp, err := s.client.Do(req)
	if err != nil {
		httpx.HandleErr(w, r, unavailableErr())
		return
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	_ = resp.Body.Close()
	if err != nil {
		httpx.HandleErr(w, r, unavailableErr())
		return
	}
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusBadRequest {
		httpx.HandleErr(w, r, httpx.ErrValidation("gif_id", "api.gifs.invalid_id"))
		return
	}
	if resp.StatusCode != http.StatusOK {
		httpx.HandleErr(w, r, unavailableErr())
		return
	}

	var single giphySingleResponse
	if json.Unmarshal(body, &single) != nil || single.Data.ID == "" {
		httpx.HandleErr(w, r, httpx.ErrValidation("gif_id", "api.gifs.invalid_id"))
		return
	}
	// Enforce rating=g strictly even when fetching by ID directly.
	if rating := strings.TrimSpace(single.Data.Rating); rating != "" && !strings.EqualFold(rating, "g") {
		httpx.HandleErr(w, r, httpx.ErrValidation("gif_id", "api.gifs.invalid_id"))
		return
	}

	raw, dlErr := s.downloadGifBytes(ctx, single.Data.Images)
	if dlErr != nil {
		httpx.HandleErr(w, r, dlErr)
		return
	}

	filename := safeGifFilename(single.Data.Title, single.Data.ID)
	rec, err := s.attachments.SaveMessageBytes(ctx, u, msgID, filename, "gif", "image/gif", raw)
	if err != nil {
		httpx.HandleErr(w, r, err)
		return
	}
	httpx.Success(w, s.attachments.ToJSON(rec, u.ID), http.StatusCreated)
}

func (s *Service) getCached(key string) map[string]any {
	now := time.Now()
	s.mu.RLock()
	ent, ok := s.cache[key]
	s.mu.RUnlock()
	if !ok || now.After(ent.expiresAt) {
		return nil
	}
	return ent.payload
}

func (s *Service) setCached(key string, payload map[string]any) {
	now := time.Now()
	s.mu.Lock()
	if len(s.cache) >= maxCacheSize {
		for k, v := range s.cache {
			if now.After(v.expiresAt) {
				delete(s.cache, k)
			}
		}
		if len(s.cache) >= maxCacheSize {
			s.cache = make(map[string]cacheEntry)
		}
	}
	s.cache[key] = cacheEntry{payload: payload, expiresAt: now.Add(cacheTTL)}
	s.mu.Unlock()
}

func (s *Service) baseURL() string {
	b := strings.TrimRight(strings.TrimSpace(s.cfg.GifAPIBase), "/")
	if b == "" {
		return "https://api.giphy.com/v1/gifs"
	}
	return b
}

func (s *Service) fetchList(ctx context.Context, suffix string, reqOffset int) (map[string]any, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.baseURL()+suffix, nil)
	if err != nil {
		return nil, unavailableErr()
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, unavailableErr()
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	_ = resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusOK {
		return nil, unavailableErr()
	}

	var parsed giphyListResponse
	if json.Unmarshal(raw, &parsed) != nil {
		return nil, unavailableErr()
	}

	items := make([]map[string]any, 0, len(parsed.Data))
	for _, g := range parsed.Data {
		preview, pw, ph := pickPreviewRendition(g.Images)
		if g.ID == "" || preview == "" {
			continue
		}
		items = append(items, map[string]any{
			"id":          g.ID,
			"title":       strings.TrimSpace(g.Title),
			"preview_url": preview,
			"width":       pw,
			"height":      ph,
		})
	}

	out := map[string]any{"items": items}
	nextOff := parsed.Pagination.Offset + parsed.Pagination.Count
	if parsed.Pagination.Count == 0 && len(items) > 0 {
		nextOff = reqOffset + len(items)
	}
	if parsed.Pagination.Count > 0 && nextOff < parsed.Pagination.TotalCount && nextOff <= maxGiphyOff {
		out["next"] = strconv.Itoa(nextOff)
	}
	return out, nil
}

func (s *Service) downloadGifBytes(ctx context.Context, images map[string]giphyImageRendition) ([]byte, error) {
	order := []string{"downsized", "downsized_medium", "fixed_width", "downsized_large", "fixed_width_small", "original"}
	for _, key := range order {
		rend, ok := images[key]
		if !ok || strings.TrimSpace(rend.URL) == "" {
			continue
		}
		if sz, err := strconv.ParseInt(strings.TrimSpace(rend.Size), 10, 64); err == nil && sz > attachments.MaxFileBytes {
			continue
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, rend.URL, nil)
		if err != nil {
			continue
		}
		resp, err := s.client.Do(req)
		if err != nil {
			continue
		}
		raw, rerr := io.ReadAll(io.LimitReader(resp.Body, attachments.MaxFileBytes+1))
		_ = resp.Body.Close()
		if rerr != nil || resp.StatusCode != http.StatusOK {
			continue
		}
		if len(raw) == 0 || len(raw) > attachments.MaxFileBytes {
			continue
		}
		if !bytes.HasPrefix(raw, []byte("GIF87a")) && !bytes.HasPrefix(raw, []byte("GIF89a")) {
			continue
		}
		return raw, nil
	}
	return nil, unavailableErr()
}

func pickPreviewRendition(images map[string]giphyImageRendition) (string, int, int) {
	for _, key := range []string{"fixed_width_small", "fixed_width_downsampled", "fixed_width", "downsized", "original"} {
		if r, ok := images[key]; ok && strings.TrimSpace(r.URL) != "" {
			w, _ := strconv.Atoi(strings.TrimSpace(r.Width))
			h, _ := strconv.Atoi(strings.TrimSpace(r.Height))
			if w <= 0 {
				w = 200
			}
			if h <= 0 {
				h = 150
			}
			return strings.TrimSpace(r.URL), w, h
		}
	}
	return "", 0, 0
}

func safeGifFilename(title, gifID string) string {
	clean := strings.TrimSpace(title)
	var b strings.Builder
	for _, r := range clean {
		switch {
		case r == '/' || r == '\\' || r == ':' || r == '*' || r == '?' || r == '"' || r == '<' || r == '>' || r == '|':
		default:
			b.WriteRune(r)
		}
	}
	name := strings.TrimSpace(b.String())
	if name == "" {
		name = "gif-" + gifID
	}
	name = support.TruncateRunes(name, 120)
	if !strings.HasSuffix(strings.ToLower(name), ".gif") {
		name += ".gif"
	}
	return name
}

func parseLimit(raw string) int {
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n <= 0 {
		return defaultLimit
	}
	if n > maxLimit {
		return maxLimit
	}
	return n
}

func parseOffset(raw string) int {
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n < 0 {
		return 0
	}
	if n > maxGiphyOff {
		return maxGiphyOff
	}
	return n
}

func strVal(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}
