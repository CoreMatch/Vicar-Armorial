package community

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/CoreMatch/Vicar/bridge"
	"github.com/CoreMatch/Vicar/bridgeapi"
	"github.com/redis/go-redis/v9"
	"golang.org/x/sync/singleflight"
)

var texturePattern = regexp.MustCompile(`/textures/([a-f0-9]{64})$`)

type skinClient struct {
	base   string
	client *http.Client
	cache  *redis.Client
	jobs   singleflight.Group
}

func newSkinClient(config *AccountsConfig) (*skinClient, error) {
	result := &skinClient{base: config.YggdrasilURL, client: bridgeapi.Client(4 * time.Second)}
	if config.redisURL != "" {
		options, err := redis.ParseURL(config.redisURL)
		if err != nil {
			return nil, errors.New("invalid Redis URL")
		}
		options.DialTimeout = 2 * time.Second
		options.ReadTimeout = 400 * time.Millisecond
		options.WriteTimeout = 400 * time.Millisecond
		options.MaxRetries = -1
		options.ContextTimeoutEnabled = true
		result.cache = redis.NewClient(options)
	}
	return result, nil
}

func (s *skinClient) close() {
	if s.cache != nil {
		_ = s.cache.Close()
	}
}

func (s *skinClient) get(ctx context.Context, path string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", s.base+path, nil)
	if err != nil {
		return nil, err
	}
	return s.client.Do(req)
}

func (s *skinClient) download(ctx context.Context, hash string) ([]byte, error) {
	res, err := s.get(ctx, "/textures/"+hash)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode == 404 {
		return nil, nil
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return nil, errors.New("texture unavailable")
	}
	const limit = 1024 * 1024
	body, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if len(body) > limit {
		return nil, errors.New("texture too large")
	}
	return body, err
}

type texture struct {
	URL      string `json:"url"`
	Metadata struct {
		Model string `json:"model"`
	} `json:"metadata"`
}

func textureHash(texture *texture) string {
	if texture == nil {
		return ""
	}
	parsed, err := url.Parse(texture.URL)
	if err != nil || !parsed.IsAbs() {
		return ""
	}
	if matched := texturePattern.FindStringSubmatch(parsed.Path); len(matched) == 2 {
		return matched[1]
	}
	return ""
}

func (s *skinClient) profile(ctx context.Context, id string) (*texture, *texture, string) {
	res, err := s.get(ctx, "/sessionserver/session/minecraft/profile/"+id)
	if err != nil {
		return nil, nil, "skinProfileFailed"
	}
	defer res.Body.Close()
	if res.StatusCode == 404 || res.StatusCode == 204 {
		return nil, nil, "profileNotFound"
	}
	var profile *struct {
		Properties []struct {
			Name  string `json:"name"`
			Value string `json:"value"`
		} `json:"properties"`
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 || bridgeapi.Decode(res.Body, 32_768, &profile) != nil || profile == nil {
		return nil, nil, "skinProfileFailed"
	}
	for _, property := range profile.Properties {
		if property.Name != "textures" {
			continue
		}
		var data struct {
			Textures struct{ Skin, Cape *texture } `json:"textures"`
		}
		value := strings.NewReplacer("-", "+", "_", "/", " ", "", "\t", "", "\r", "", "\n", "").Replace(property.Value)
		contents, err := base64.RawStdEncoding.DecodeString(strings.TrimRight(value, "="))
		if err != nil || json.Unmarshal(contents, &data) != nil {
			return nil, nil, "skinProfileFailed"
		}
		if data.Textures.Skin != nil {
			return data.Textures.Skin, data.Textures.Cape, ""
		}
		break
	}
	return nil, nil, "noSkin"
}

func (s *skinClient) preview(ctx context.Context, profile string) ([]byte, string) {
	skin, cape, problem := s.profile(ctx, profile)
	if problem != "" {
		return nil, problem
	}
	hash := textureHash(skin)
	if hash == "" {
		return nil, "invalidSkinURL"
	}
	capeHash := textureHash(cape)
	model := skin.Metadata.Model
	if model != "slim" && model != "default" {
		model = "auto"
	}
	capeKey := capeHash
	if capeKey == "" {
		capeKey = "none"
	}
	key := "vicar:skin:v3:" + hash + ":" + model + ":" + capeKey
	value, err, _ := s.jobs.Do(key, func() (any, error) { return s.generate(ctx, key, hash, model, capeHash) })
	if err != nil {
		return nil, "previewFailed"
	}
	data := value.([]byte)
	if data == nil {
		return nil, "missingSkin"
	}
	return data, ""
}

func (s *skinClient) generate(ctx context.Context, key, hash, model, capeHash string) ([]byte, error) {
	if s.cache != nil {
		cacheCtx, cancel := context.WithTimeout(ctx, 400*time.Millisecond)
		cached, err := s.cache.Get(cacheCtx, key).Result()
		cancel()
		if err == nil && len(cached) < 8*1024*1024 {
			if bytes, err := base64.StdEncoding.DecodeString(cached); err == nil && len(bytes) > 6 {
				return bytes, nil
			}
		}
	}
	var cape <-chan []byte
	if capeHash != "" {
		result := make(chan []byte, 1)
		cape = result
		go func() {
			data, _ := s.download(ctx, capeHash)
			result <- data
		}()
	}
	data, err := s.download(ctx, hash)
	var capeData []byte
	if cape != nil {
		capeData = <-cape
	}
	if err != nil || data == nil {
		return nil, err
	}
	renderCtx, stop := context.WithTimeout(ctx, 5*time.Second)
	gif, err := render(renderCtx, data, model, capeData)
	stop()
	if err == nil && s.cache != nil && (capeHash == "" || capeData != nil) {
		cacheCtx, cancel := context.WithTimeout(ctx, 400*time.Millisecond)
		_ = s.cache.Set(cacheCtx, key, base64.StdEncoding.EncodeToString(gif), 24*time.Hour).Err()
		cancel()
	}
	return gif, err
}

func (c *community) previewHTTP(w http.ResponseWriter, r *http.Request) {
	id, suffix := strings.CutSuffix(r.PathValue("preview"), ".gif")
	var result []byte
	err := sql.ErrNoRows
	if suffix && ticketPattern.MatchString(id) {
		err = c.db.QueryRow("SELECT gif FROM skin_preview WHERE id=? AND expires>?",
			bridgeapi.Fingerprint(id), time.Now().UnixMilli()).Scan(&result)
	}
	if errors.Is(err, sql.ErrNoRows) {
		bridgeapi.Failure(w, 404, "route_not_found", "Preview expired")
		return
	}
	if err != nil {
		fail(w, err)
		return
	}
	w.Header().Set("Cache-Control", "private, max-age=60")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Type", "image/gif")
	_, _ = w.Write(result)
}

func (c *community) sendPreview(event bridge.Event, locale, profile string) error {
	gif, problem := c.skins.preview(c.ctx, profile)
	if problem != "" {
		c.adapter.Send(c.ctx, event.Group, localized(locale, problem), event.ID)
		return nil
	}
	id := randomCode(24)
	tx, err := c.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec("INSERT INTO skin_preview VALUES (?,?,?)", bridgeapi.Fingerprint(id), gif, time.Now().Add(10*time.Minute).UnixMilli()); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM skin_preview WHERE rowid IN (SELECT rowid FROM skin_preview ORDER BY rowid DESC LIMIT -1 OFFSET 96)"); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	_, api := c.panelLinks()
	link := api + "/v1/skin-previews/" + id + ".gif"
	caption := with(locale, "previewLink", "link", link)
	if sender, ok := c.adapter.(bridge.GIFSender); ok && sender.SendGIF(c.ctx, event.Group, gif, event.ID, caption).Status == "delivered" {
		return nil
	}
	c.adapter.Send(c.ctx, event.Group, caption, event.ID)
	return nil
}
