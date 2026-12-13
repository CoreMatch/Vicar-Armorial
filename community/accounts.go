package community

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/CoreMatch/Vicar/bridge"
	"github.com/CoreMatch/Vicar/bridgeapi"
)

const accountSchema = `
CREATE TABLE IF NOT EXISTS qq_binding (
	instance TEXT NOT NULL, sender TEXT NOT NULL, uid INTEGER NOT NULL,
	name TEXT NOT NULL, profile TEXT, PRIMARY KEY (instance,sender), UNIQUE(instance,uid)
);
CREATE TABLE IF NOT EXISTS qq_binding_request (
	id TEXT PRIMARY KEY, instance TEXT NOT NULL, sender TEXT NOT NULL,
	destination TEXT NOT NULL, expires INTEGER NOT NULL, UNIQUE(instance,sender)
);
CREATE TABLE IF NOT EXISTS qq_binding_candidate (
	request_id TEXT NOT NULL REFERENCES qq_binding_request(id) ON DELETE CASCADE,
	proof TEXT PRIMARY KEY, uid INTEGER NOT NULL, name TEXT NOT NULL, profile TEXT,
	UNIQUE(request_id,uid)
);`

var ticketPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{32}$`)
var codePattern = regexp.MustCompile(`^[0-9]{8}$`)
var legacyCodePattern = regexp.MustCompile(`^[A-Za-z0-9_-]{16}$`)
var profilePattern = regexp.MustCompile(`^[a-f0-9]{32}$`)
var bearerPattern = regexp.MustCompile(`^[A-Za-z0-9._~+/-]+=*$`)
var errUnauthorized = errors.New("upstream credential denied")

type binding struct {
	uid     int64
	name    string
	profile sql.NullString
}

type identity struct {
	UID      int64  `json:"uid"`
	Username string `json:"username"`
	UUID     string `json:"uuid"`
	Locale   string `json:"locale"`
}

type identityCache struct {
	user   identity
	expiry time.Time
}

type accountClient struct {
	config      *AccountsConfig
	client      *http.Client
	mu          sync.Mutex
	identities  map[int64]identityCache
	token       string
	tokenExpiry time.Time
}

type profileInfo struct {
	Profile *struct {
		ID string `json:"id"`
	} `json:"profile"`
}

type query interface {
	QueryRow(string, ...any) *sql.Row
}

func (c *community) getBinding(db query, sender string) (binding, error) {
	var result binding
	err := db.QueryRow("SELECT uid,name,profile FROM qq_binding WHERE instance=? AND sender=?", c.instance, sender).
		Scan(&result.uid, &result.name, &result.profile)
	if errors.Is(err, sql.ErrNoRows) {
		return result, nil
	}
	return result, err
}

func (a *accountClient) request(ctx context.Context, method, endpoint, authorization string, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", authorization)
	return a.send(req, out)
}

func (a *accountClient) send(request *http.Request, out any) error {
	res, err := a.client.Do(request)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode == 401 || res.StatusCode == 403 {
		return errUnauthorized
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return fmt.Errorf("account endpoint returned %d", res.StatusCode)
	}
	envelope := struct {
		Success bool `json:"success"`
		Data    any  `json:"data"`
	}{Data: out}
	if err := bridgeapi.Decode(res.Body, 8192, &envelope); err != nil || !envelope.Success {
		return errors.New("invalid account response")
	}
	return nil
}

func (a *accountClient) armorialUser(r *http.Request) (identity, error) {
	var user identity
	authorization := r.Header.Get("Authorization")
	bearer, ok := strings.CutPrefix(authorization, "Bearer ")
	if !ok || !bearerPattern.MatchString(bearer) {
		return user, errUnauthorized
	}
	if err := a.request(r.Context(), "POST", a.config.ArmorialURL+"/user", authorization, &user); err != nil {
		return user, err
	}
	if user.UID <= 0 || user.UID > (1<<53)-1 {
		return user, errUnauthorized
	}
	return user, nil
}

func (a *accountClient) profileBearer(ctx context.Context) (string, error) {
	a.mu.Lock()
	if time.Until(a.tokenExpiry) > 30*time.Second {
		defer a.mu.Unlock()
		return a.token, nil
	}
	a.mu.Unlock()
	values := url.Values{"grant_type": {"client_credentials"}, "scope": {"ops.users.read"}}
	req, err := http.NewRequestWithContext(ctx, "POST", a.config.ArmorialURL+"/oauth/token", strings.NewReader(values.Encode()))
	if err != nil {
		return "", err
	}
	req.SetBasicAuth(a.config.clientID, a.config.clientSecret)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	var result struct {
		AccessToken string  `json:"access_token"`
		ExpiresIn   float64 `json:"expires_in"`
	}
	if err := a.send(req, &result); err != nil {
		return "", err
	}
	if !bearerPattern.MatchString(result.AccessToken) || result.ExpiresIn <= 0 {
		return "", errors.New("profile lookup credential unavailable")
	}
	token := "Bearer " + result.AccessToken
	a.mu.Lock()
	a.token, a.tokenExpiry = token, time.Now().Add(time.Duration(min(result.ExpiresIn, 86400)*float64(time.Second)))
	a.mu.Unlock()
	return token, nil
}

func (a *accountClient) identity(ctx context.Context, uid int64) (identity, error) {
	a.mu.Lock()
	cached := a.identities[uid]
	a.mu.Unlock()
	if time.Now().Before(cached.expiry) {
		return cached.user, nil
	}
	bearer, err := a.profileBearer(ctx)
	if err != nil {
		return identity{}, err
	}
	var user identity
	if err := a.request(ctx, "GET", fmt.Sprintf("%s/services/users/by-uid/%d", a.config.ArmorialURL, uid), bearer, &user); err != nil {
		return user, err
	}
	if !profilePattern.MatchString(user.UUID) {
		return user, errors.New("invalid Armorial user UUID")
	}
	a.mu.Lock()
	a.identities[uid] = identityCache{user, time.Now().Add(30 * time.Second)}
	a.mu.Unlock()
	return user, nil
}

func (a *accountClient) currentProfile(ctx context.Context, account binding) (string, error) {
	if a.config.ProfileLookup == nil {
		return account.profile.String, nil
	}
	user, err := a.identity(ctx, account.uid)
	if err != nil {
		return "", err
	}
	bearer, err := a.profileBearer(ctx)
	if err != nil {
		return "", err
	}
	var result profileInfo
	if err := a.request(ctx, "GET", a.config.YggdrasilURL+"/admin/default-profile/"+user.UUID, bearer, &result); err != nil {
		return "", err
	}
	if result.Profile == nil {
		return "", nil
	}
	if !profilePattern.MatchString(result.Profile.ID) {
		return "", errors.New("invalid default profile")
	}
	return result.Profile.ID, nil
}

func randomCode(size int) string {
	return base64.RawURLEncoding.EncodeToString(randBytes(size))
}

func randBytes(size int) []byte {
	result := make([]byte, size)
	_, _ = rand.Read(result)
	return result
}

func shortProof(requestID, code string) string {
	return bridgeapi.Fingerprint("binding:" + requestID + ":" + code)
}

func (c *community) start(sender, destination, locale string) (string, error) {
	tx, err := c.db.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	bound, err := c.getBinding(tx, sender)
	if err != nil {
		return "", err
	}
	if bound.uid != 0 {
		return c.message(locale, "alreadyBound"), nil
	}
	if _, err := tx.Exec("DELETE FROM qq_binding_request WHERE instance=? AND sender=?", c.instance, sender); err != nil {
		return "", err
	}
	ticket := randomCode(24)
	_, err = tx.Exec("INSERT INTO qq_binding_request VALUES (?,?,?,?,?)", bridgeapi.Fingerprint(ticket), c.instance, sender, destination, time.Now().Add(10*time.Minute).UnixMilli())
	if err != nil {
		return "", err
	}
	page, _ := c.panelLinks()
	return with(locale, "bindingLink", "link", page+ticket), tx.Commit()
}

func (c *community) pending(db query, sender, destination string) (string, error) {
	var id string
	err := db.QueryRow("SELECT id FROM qq_binding_request WHERE instance=? AND sender=? AND destination=? AND expires>?",
		c.instance, sender, destination, time.Now().UnixMilli()).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

func (c *community) confirm(sender, destination, code string) (string, error) {
	tx, err := c.db.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	id, err := c.pending(tx, sender, destination)
	if err != nil {
		return "", err
	}
	proof := bridgeapi.Fingerprint(code)
	if codePattern.MatchString(code) {
		proof = shortProof(id, code)
	}
	var candidate binding
	err = tx.QueryRow("SELECT uid,name,profile FROM qq_binding_candidate WHERE proof=? AND request_id=?", proof, id).
		Scan(&candidate.uid, &candidate.name, &candidate.profile)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	bound, err := c.getBinding(tx, sender)
	if err != nil {
		return "", err
	}
	if candidate.uid == 0 {
		if bound.uid != 0 {
			return "invalidCodeLinked", nil
		}
		return "invalidCode", nil
	}
	if bound.uid != 0 && bound.uid != candidate.uid {
		return "unlinkFirst", nil
	}
	var owner string
	err = tx.QueryRow("SELECT sender FROM qq_binding WHERE instance=? AND uid=?", c.instance, candidate.uid).Scan(&owner)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	if owner != "" && owner != sender {
		return "accountTaken", nil
	}
	if _, err := tx.Exec(`INSERT INTO qq_binding VALUES (?,?,?,?,?)
		ON CONFLICT(instance,sender) DO UPDATE SET uid=excluded.uid,name=excluded.name,profile=excluded.profile`,
		c.instance, sender, candidate.uid, candidate.name, candidate.profile); err != nil {
		return "", err
	}
	if _, err := tx.Exec("DELETE FROM qq_binding_request WHERE id=?", id); err != nil {
		return "", err
	}
	if candidate.profile.Valid {
		return "bindingComplete", tx.Commit()
	}
	return "bindingCompleteNoProfile", tx.Commit()
}

func (c *community) expireBinding(w http.ResponseWriter) {
	bridgeapi.Failure(w, 404, "botbridge_binding_expired", "Binding link expired")
}

func (c *community) claim(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	var body struct {
		Ticket    string `json:"ticket"`
		ShortCode bool   `json:"short_code"`
	}
	if !readObject(w, r, &body, "ticket", "short_code?") {
		return
	}
	if !ticketPattern.MatchString(body.Ticket) {
		bridgeapi.Failure(w, 400, "invalid_request", "Invalid binding link")
		return
	}
	id := bridgeapi.Fingerprint(body.Ticket)
	var expires int64
	err := c.db.QueryRow("SELECT expires FROM qq_binding_request WHERE id=? AND instance=? AND expires>?", id, c.instance, time.Now().UnixMilli()).Scan(&expires)
	if errors.Is(err, sql.ErrNoRows) {
		c.expireBinding(w)
		return
	}
	if err != nil {
		fail(w, err)
		return
	}
	user, err := c.accounts.armorialUser(r)
	if err != nil {
		accountFailure(w, err)
		return
	}
	var profile profileInfo
	if err := c.accounts.request(r.Context(), "GET", c.accounts.config.YggdrasilURL+"/player/profile", r.Header.Get("Authorization"), &profile); err != nil {
		accountFailure(w, err)
		return
	}
	candidate := binding{uid: user.UID, name: bridge.PlainText(user.Username)}
	if profile.Profile != nil {
		value := strings.ToLower(strings.ReplaceAll(profile.Profile.ID, "-", ""))
		if !profilePattern.MatchString(value) {
			fail(w, errors.New("invalid game profile"))
			return
		}
		candidate.profile = sql.NullString{String: value, Valid: true}
	}
	if candidate.name == "" || strings.Contains(candidate.name, "\n") || utf8.RuneCountInString(candidate.name) > 64 {
		fail(w, errors.New("invalid account name"))
		return
	}
	reply, err := c.saveCandidate(id, candidate, body.ShortCode)
	if errors.Is(err, sql.ErrNoRows) || (reply == nil && err == nil) {
		c.expireBinding(w)
		return
	}
	if err != nil {
		fail(w, err)
		return
	}
	bridgeapi.Success(w, 200, reply)
}

func (c *community) saveCandidate(id string, candidate binding, short bool) (map[string]string, error) {
	tx, err := c.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var expires int64
	err = tx.QueryRow("SELECT expires FROM qq_binding_request WHERE id=? AND instance=? AND expires>?", id, c.instance, time.Now().UnixMilli()).Scan(&expires)
	if err != nil {
		return nil, err
	}
	var count int
	if err := tx.QueryRow("SELECT count(*) FROM qq_binding_candidate WHERE request_id=? AND uid<>?", id, candidate.uid).Scan(&count); err != nil {
		return nil, err
	}
	if count >= 8 {
		return nil, nil
	}
	var code, proof string
	for {
		if short {
			n, err := rand.Int(rand.Reader, big.NewInt(100_000_000))
			if err != nil {
				return nil, err
			}
			code = fmt.Sprintf("%08d", n.Int64())
			proof = shortProof(id, code)
		} else {
			code = randomCode(12)
			proof = bridgeapi.Fingerprint(code)
		}
		err := tx.QueryRow("SELECT 1 FROM qq_binding_candidate WHERE proof=?", proof).Scan(&count)
		if errors.Is(err, sql.ErrNoRows) {
			break
		}
		if err != nil {
			return nil, err
		}
	}
	_, err = tx.Exec(`INSERT INTO qq_binding_candidate VALUES (?,?,?,?,?)
		ON CONFLICT(request_id,uid) DO UPDATE SET proof=excluded.proof,name=excluded.name,profile=excluded.profile`,
		id, proof, candidate.uid, candidate.name, candidate.profile)
	if err != nil {
		return nil, err
	}
	result := map[string]string{"confirmation": code, "username": candidate.name}
	if short {
		result["expires_at"] = time.UnixMilli(expires).UTC().Format("2006-01-02T15:04:05.000Z")
	}
	return result, tx.Commit()
}

func (c *community) unlink(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	user, err := c.accounts.armorialUser(r)
	if err != nil {
		accountFailure(w, err)
		return
	}
	removed, err := c.remove("", user.UID)
	if err != nil {
		fail(w, err)
		return
	}
	bridgeapi.Success(w, 200, map[string]bool{"unlinked": removed})
}

func (c *community) remove(sender string, uid int64) (bool, error) {
	tx, err := c.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if sender == "" {
		err = tx.QueryRow("SELECT sender FROM qq_binding WHERE instance=? AND uid=?", c.instance, uid).Scan(&sender)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
	}
	if _, err := tx.Exec("DELETE FROM qq_binding_request WHERE instance=? AND sender=?", c.instance, sender); err != nil {
		return false, err
	}
	if len(c.routes) > 0 {
		if _, err := tx.Exec("DELETE FROM chat_whisper_ticket WHERE instance=? AND sender=?", c.instance, sender); err != nil {
			return false, err
		}
	}
	result, err := tx.Exec("DELETE FROM qq_binding WHERE instance=? AND sender=?", c.instance, sender)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return n != 0, tx.Commit()
}

// PortalCharacterName resolves a bound Minecraft name without returning its ID.
func (c *community) PortalCharacterName(ctx context.Context, sender string) string {
	if c.accounts == nil || c.skins == nil {
		return ""
	}
	account, err := c.getBinding(c.db, sender)
	if err != nil || account.uid == 0 {
		return ""
	}
	id, err := c.accounts.currentProfile(ctx, account)
	if err != nil || !profilePattern.MatchString(id) {
		return ""
	}
	response, err := c.skins.get(ctx, "/sessionserver/session/minecraft/profile/"+id)
	if err != nil {
		return ""
	}
	defer response.Body.Close()
	var profile struct {
		Name string `json:"name"`
	}
	if response.StatusCode != http.StatusOK || bridgeapi.Decode(response.Body, 32_768, &profile) != nil {
		return ""
	}
	return profile.Name
}
