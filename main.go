package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type config struct {
	emby, key, openlist, token string
	port                       int
}

type gateway struct {
	cfg            config
	emby, openlist *url.URL
	proxy          *httputil.ReverseProxy
	api            *http.Client
}

type routeKind uint8

const (
	routePassthrough routeKind = iota
	routePlaybackInfo
	routePlayerScript
	routeVideoDirect
)

type requestPlan struct {
	original       *http.Request
	kind           routeKind
	itemID         string
	playbackUserID string
}

type requestPlanKey struct{}

type videoOutcome uint8

const (
	outcomePassthrough videoOutcome = iota
	outcomeRedirect
	outcomeFallback
)

type videoStage string

const (
	stageAuth     videoStage = "auth"
	stageItem     videoStage = "item"
	stageSource   videoStage = "source"
	stageOpenList videoStage = "openlist"
)

type fallbackReason string

const (
	reasonNone             fallbackReason = ""
	reasonMissingIdentity  fallbackReason = "missing_identity"
	reasonUserUnconfirmed  fallbackReason = "user_unconfirmed"
	reasonPlaybackDisabled fallbackReason = "playback_disabled"
	reasonItemNotFound     fallbackReason = "item_not_found"
	reasonSourceNotFound   fallbackReason = "source_not_found"
	reasonOpenListMismatch fallbackReason = "openlist_mismatch"
	reasonRequest          fallbackReason = "request"
	reasonTimeout          fallbackReason = "timeout"
	reasonCanceled         fallbackReason = "canceled"
	reasonTransport        fallbackReason = "transport"
	reasonStatus           fallbackReason = "status"
	reasonJSON             fallbackReason = "json"
	reasonAPI              fallbackReason = "api"
	reasonURL              fallbackReason = "url"
)

type videoDecision struct {
	outcome    videoOutcome
	stage      videoStage
	reason     fallbackReason
	statusCode int
	apiCode    int
	rawURL     string
	itemFound  bool
}

var (
	authParameter    = regexp.MustCompile(`(?i)(?:^|[\s,])(UserId|DeviceId|Token)=("[^"]*"|[^,\s]+)`)
	playbackRoute    = regexp.MustCompile(`(?i)^(?:/emby)?/items/([^/]+)/playbackinfo$`)
	videoRoute       = regexp.MustCompile(`(?i)^(?:/emby)?/videos/([^/]+)/(?:stream(?:\.[^/]+)?|original(?:\.[^/]+)?)$`)
	playerExpression = regexp.MustCompile(`mediaSource\.IsRemote\s*&&\s*"DirectPlay"\s*===\s*playMethod\s*\?\s*null\s*:\s*"anonymous"`)
)

func classifyRequest(r *http.Request) requestPlan {
	if r.Method == "GET" || r.Method == "POST" {
		if match := playbackRoute.FindStringSubmatch(r.URL.Path); len(match) > 0 {
			return requestPlan{original: r, kind: routePlaybackInfo, itemID: match[1]}
		}
	}
	if r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/basehtmlplayer.js") {
		return requestPlan{original: r, kind: routePlayerScript}
	}
	if r.Method == "GET" && r.Header.Get("Upgrade") == "" {
		if match := videoRoute.FindStringSubmatch(r.URL.Path); len(match) > 0 {
			last := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
			direct := strings.EqualFold(queryValue(r.URL.Query(), "Static"), "true") || strings.HasPrefix(strings.ToLower(last), "original")
			if direct {
				return requestPlan{original: r, kind: routeVideoDirect, itemID: match[1]}
			}
		}
	}
	return requestPlan{original: r, kind: routePassthrough}
}

func requestPlanFrom(r *http.Request) *requestPlan {
	if p, ok := r.Context().Value(requestPlanKey{}).(*requestPlan); ok && p != nil {
		return p
	}
	p := classifyRequest(r)
	return &p
}

func loadConfig() (config, error) {
	env := map[string]string{}
	for _, key := range []string{"EMBY_HOST", "EMBY_API_KEY", "OPENLIST_ADDR", "OPENLIST_TOKEN", "PORT"} {
		if value, ok := os.LookupEnv(key); ok {
			env[key] = value
		}
	}
	for _, k := range []string{"EMBY_HOST", "EMBY_API_KEY", "OPENLIST_ADDR", "OPENLIST_TOKEN"} {
		if env[k] == "" {
			return config{}, fmt.Errorf("missing env: %s", k)
		}
	}
	port := 18096
	if value, ok := env["PORT"]; ok {
		n, err := strconv.Atoi(value)
		if err != nil || n < 1 || n > 65535 {
			return config{}, fmt.Errorf("invalid env: PORT must be an integer from 1 to 65535")
		}
		port = n
	}
	for _, key := range []string{"EMBY_HOST", "OPENLIST_ADDR"} {
		u, err := url.Parse(env[key])
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return config{}, fmt.Errorf("invalid env: %s must be an HTTP(S) base URL", key)
		}
		env[key] = strings.TrimRight(env[key], "/")
	}
	return config{
		emby:     env["EMBY_HOST"],
		key:      env["EMBY_API_KEY"],
		openlist: env["OPENLIST_ADDR"],
		token:    env["OPENLIST_TOKEN"],
		port:     port,
	}, nil
}

func newGateway(c config) *gateway {
	emby, _ := url.Parse(c.emby)
	openlist, _ := url.Parse(c.openlist)
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DisableCompression = true
	transport.MaxIdleConnsPerHost = 16
	g := &gateway{
		cfg:      c,
		emby:     emby,
		openlist: openlist,
		api: &http.Client{
			Transport:     transport,
			Timeout:       15 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
	g.proxy = &httputil.ReverseProxy{
		Transport: transport,
		Rewrite: func(p *httputil.ProxyRequest) {
			plan := requestPlanFrom(p.In)
			p.SetURL(emby)
			if p.In.Context().Value(requestPlanKey{}) == nil {
				p.Out = p.Out.WithContext(context.WithValue(p.Out.Context(), requestPlanKey{}, plan))
			}
			p.Out.Host = p.In.Host
			p.Out.URL.RawQuery = p.In.URL.RawQuery
			p.SetXForwarded()
			if plan.kind == routePlaybackInfo || plan.kind == routePlayerScript {
				p.Out.Header.Set("Accept-Encoding", "identity")
			}
		},
		ModifyResponse: g.modifyResponse,
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			// Transport errors may contain URLs with caller credentials.
			log.Printf("[server] proxy_failed reason=transport")
			w.WriteHeader(http.StatusBadGateway)
		},
	}
	return g
}

func queryValue(q url.Values, key string) string {
	if value := q.Get(key); value != "" {
		return value
	}
	for name, values := range q {
		if strings.EqualFold(name, key) && len(values) > 0 {
			return values[0]
		}
	}
	return ""
}

func setQuery(q url.Values, key, value string) {
	for name := range q {
		if strings.EqualFold(name, key) {
			delete(q, name)
		}
	}
	q.Set(key, value)
}

func requestValue(r *http.Request, key string) string {
	q := r.URL.Query()
	if value := queryValue(q, key); value != "" {
		return value
	}
	if key == "Token" {
		for _, value := range []string{r.Header.Get("X-Emby-Token"), queryValue(q, "api_key"), queryValue(q, "X-Emby-Token")} {
			if value != "" {
				return value
			}
		}
	}
	if key == "DeviceId" {
		for _, value := range []string{queryValue(q, "X-Emby-Device-Id"), r.Header.Get("X-Emby-Device-Id")} {
			if value != "" {
				return value
			}
		}
	}
	for _, header := range []string{"Authorization", "X-Emby-Authorization"} {
		for _, pair := range authParameter.FindAllStringSubmatch(r.Header.Get(header), -1) {
			if strings.EqualFold(pair[1], key) {
				return strings.Trim(pair[2], `"`)
			}
		}
	}
	return ""
}

func (g *gateway) openlistPath(path string) string {
	u, err := url.Parse(path)
	prefix := strings.TrimRight(g.openlist.Path, "/") + "/d/"
	if err != nil || u.User != nil || !strings.EqualFold(u.Scheme, g.openlist.Scheme) || !strings.EqualFold(u.Host, g.openlist.Host) || !strings.HasPrefix(u.Path, prefix) || len(u.Path) == len(prefix) {
		return ""
	}
	return "/" + strings.TrimPrefix(u.Path, prefix)
}

func (g *gateway) modifyResponse(res *http.Response) error {
	plan := requestPlanFrom(res.Request)
	r := plan.original
	if r == nil {
		r = res.Request
	}
	if res.StatusCode != http.StatusOK || (plan.kind != routePlaybackInfo && plan.kind != routePlayerScript) || (res.Header.Get("Content-Encoding") != "" && res.Header.Get("Content-Encoding") != "identity") {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, 8<<20+1))
	if err != nil {
		return err
	}
	if len(data) > 8<<20 {
		res.Body = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(bytes.NewReader(data), res.Body), res.Body}
		return nil
	}
	res.Body.Close()
	modified := data
	switch plan.kind {
	case routePlayerScript:
		// Only sources rewritten by this gateway receive the CORS exception.
		modified = playerExpression.ReplaceAllFunc(data, func(original []byte) []byte {
			return []byte("mediaSource.XOpenListDirectStream?null:(" + string(original) + ")")
		})
	case routePlaybackInfo:
		modified = g.playbackInfo(r, data, plan.itemID)
	}
	res.Body = io.NopCloser(bytes.NewReader(modified))
	if !bytes.Equal(data, modified) {
		res.ContentLength = int64(len(modified))
		res.Header.Set("Content-Length", strconv.Itoa(len(modified)))
		for _, key := range []string{"ETag", "Last-Modified", "Content-MD5", "Digest"} {
			res.Header.Del(key)
		}
	}
	return nil
}

func (g *gateway) playbackInfo(r *http.Request, data []byte, item string) []byte {
	var body map[string]json.RawMessage
	if json.Unmarshal(data, &body) != nil {
		return data
	}
	var sources []json.RawMessage
	if json.Unmarshal(body["MediaSources"], &sources) != nil {
		return data
	}
	changed := false
	for i, raw := range sources {
		var source map[string]json.RawMessage
		var media struct {
			ID                         string `json:"Id"`
			Path                       string
			DirectStreamURL            string `json:"DirectStreamUrl"`
			IsRemote, IsInfiniteStream bool
			MediaStreams               []struct{ Type string }
		}
		if json.Unmarshal(raw, &media) != nil || media.ID == "" || !media.IsRemote || media.IsInfiniteStream || g.openlistPath(media.Path) == "" || json.Unmarshal(raw, &source) != nil {
			continue
		}
		// PlaybackInfo JSON lacks the .strm library path, so audio-only sources are filtered via MediaStreams here.
		if len(media.MediaStreams) > 0 {
			video := false
			for _, stream := range media.MediaStreams {
				video = video || strings.EqualFold(stream.Type, "Video")
			}
			if !video {
				continue
			}
		}
		q := r.URL.Query()
		// Preserve query api_key/X-Emby-Token precedence over header tokens for caller URL compatibility.
		if queryValue(q, "api_key") == "" && queryValue(q, "X-Emby-Token") == "" {
			token := requestValue(r, "Token")
			if token == "" {
				if upstream, err := url.Parse(media.DirectStreamURL); err == nil {
					token = queryValue(upstream.Query(), "api_key")
					if token == "" {
						token = queryValue(upstream.Query(), "X-Emby-Token")
					}
				}
			}
			if token != "" {
				q.Set("api_key", token)
			}
		}
		setQuery(q, "MediaSourceId", media.ID)
		setQuery(q, "Static", "true")
		user := requestPlanFrom(r).playbackUserID
		if user == "" {
			user = requestValue(r, "UserId")
		}
		if user != "" && queryValue(q, "UserId") == "" {
			setQuery(q, "UserId", user)
		}
		if device := requestValue(r, "DeviceId"); device != "" && queryValue(q, "DeviceId") == "" && queryValue(q, "X-Emby-Device-Id") == "" {
			setQuery(q, "DeviceId", device)
		}
		var session string
		_ = json.Unmarshal(body["PlaySessionId"], &session)
		if session != "" {
			setQuery(q, "PlaySessionId", session)
		}
		// Emby clients add their API base path when resolving DirectStreamUrl.
		stream := "/videos/" + url.PathEscape(item) + "/stream?" + q.Encode()
		source["DirectStreamUrl"], _ = json.Marshal(stream)
		source["SupportsDirectPlay"] = json.RawMessage("true")
		source["SupportsDirectStream"] = json.RawMessage("true")
		source["SupportsTranscoding"] = json.RawMessage("false")
		source["XOpenListDirectStream"] = json.RawMessage("true")
		for _, key := range []string{"TranscodingUrl", "TranscodingSubProtocol", "TranscodingContainer"} {
			delete(source, key)
		}
		sources[i], _ = json.Marshal(source)
		changed = true
	}
	if !changed {
		return data
	}
	body["MediaSources"], _ = json.Marshal(sources)
	modified, err := json.Marshal(body)
	if err != nil {
		return data
	}
	log.Printf("[playback] openlist_direct item=%s", item)
	return modified
}

func transportFailureReason(err error) fallbackReason {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return reasonTimeout
	case errors.Is(err, context.Canceled):
		return reasonCanceled
	default:
		return reasonTransport
	}
}

func (g *gateway) fetchEmbyJSON(r *http.Request, path string, q url.Values, body any) (fallbackReason, int) {
	u := *g.emby
	u.Path = strings.TrimRight(u.Path, "/") + path
	u.RawPath = ""
	for _, key := range []string{"api_key", "X-Emby-Token"} {
		if value := queryValue(r.URL.Query(), key); value != "" {
			q.Set(key, value)
		}
	}
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(r.Context(), "GET", u.String(), nil)
	if err != nil {
		return reasonRequest, 0
	}
	req.Header = r.Header.Clone()
	req.Header.Del("Range")
	req.Header.Del("If-Range")
	req.Host = r.Host
	req.Header.Del("Forwarded")
	req.Header.Del("X-Forwarded-For")
	(&httputil.ProxyRequest{In: r, Out: req}).SetXForwarded()
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Accept-Encoding", "identity")
	res, err := g.api.Do(req)
	if err != nil {
		return transportFailureReason(err), 0
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return reasonStatus, res.StatusCode
	}
	if json.NewDecoder(io.LimitReader(res.Body, 8<<20)).Decode(body) != nil {
		return reasonJSON, 0
	}
	return reasonNone, 0
}

func (g *gateway) embyJSON(r *http.Request, path string, q url.Values, body any) bool {
	reason, status := g.fetchEmbyJSON(r, path, q, body)
	if reason != reasonNone {
		logEmbyLookupFailure("", reason, status)
		return false
	}
	return true
}

func (g *gateway) resolveMediaPath(r *http.Request, item string) (string, videoDecision) {
	q := url.Values{"Ids": {item}, "Fields": {"Path,MediaSources"}}
	if requestValue(r, "Token") != g.cfg.key {
		userID := requestValue(r, "UserId")
		if userID == "" {
			device := requestValue(r, "DeviceId")
			var sessions []struct {
				DeviceID string `json:"DeviceId"`
				UserID   string `json:"UserId"`
			}
			if device != "" {
				reason, status := g.fetchEmbyJSON(r, "/Sessions", url.Values{"DeviceId": {device}}, &sessions)
				if reason != reasonNone {
					return "", videoDecision{outcome: outcomeFallback, stage: stageAuth, reason: reason, statusCode: status}
				}
				for _, session := range sessions {
					if session.DeviceID == device {
						userID = session.UserID
						break
					}
				}
			}
		}
		if userID == "" {
			return "", videoDecision{outcome: outcomeFallback, stage: stageAuth, reason: reasonMissingIdentity}
		}
		var user struct {
			ID     string `json:"Id"`
			Policy struct{ EnableMediaPlayback bool }
		}
		// Seeing an item does not grant playback; Emby must authorize the caller's user policy.
		reason, status := g.fetchEmbyJSON(r, "/Users/"+url.PathEscape(userID), url.Values{}, &user)
		if reason != reasonNone {
			return "", videoDecision{outcome: outcomeFallback, stage: stageAuth, reason: reason, statusCode: status}
		}
		if !strings.EqualFold(user.ID, userID) {
			return "", videoDecision{outcome: outcomeFallback, stage: stageAuth, reason: reasonUserUnconfirmed}
		}
		if !user.Policy.EnableMediaPlayback {
			return "", videoDecision{outcome: outcomeFallback, stage: stageAuth, reason: reasonPlaybackDisabled}
		}
		q.Set("UserId", user.ID)
	}
	var body struct {
		Items []struct {
			Path         string
			MediaType    string
			MediaSources []struct {
				ID                         string `json:"Id"`
				Path                       string
				IsRemote, IsInfiniteStream bool
			}
		}
	}
	reason, status := g.fetchEmbyJSON(r, "/Items", q, &body)
	if reason != reasonNone {
		return "", videoDecision{outcome: outcomeFallback, stage: stageItem, reason: reason, statusCode: status}
	}
	if len(body.Items) != 1 {
		return "", videoDecision{outcome: outcomeFallback, stage: stageItem, reason: reasonItemNotFound}
	}
	mediaItem := body.Items[0]
	if !strings.HasSuffix(strings.ToLower(mediaItem.Path), ".strm") || strings.EqualFold(mediaItem.MediaType, "Audio") {
		return "", videoDecision{outcome: outcomePassthrough, stage: stageItem, itemFound: true}
	}
	sourceID := queryValue(r.URL.Query(), "MediaSourceId")
	for _, source := range mediaItem.MediaSources {
		if sourceID != "" && source.ID != sourceID {
			continue
		}
		if !source.IsRemote || source.IsInfiniteStream {
			return "", videoDecision{outcome: outcomePassthrough, stage: stageSource, itemFound: true}
		}
		path := g.openlistPath(source.Path)
		if path == "" {
			return "", videoDecision{outcome: outcomeFallback, stage: stageSource, reason: reasonOpenListMismatch, itemFound: true}
		}
		return path, videoDecision{outcome: outcomeRedirect, stage: stageSource, itemFound: true}
	}
	return "", videoDecision{outcome: outcomeFallback, stage: stageSource, reason: reasonSourceNotFound, itemFound: true}
}

func (g *gateway) mediaPath(r *http.Request, item string) string {
	path, _ := g.resolveMediaPath(r, item)
	return path
}

func (g *gateway) resolveOpenList(r *http.Request, path string) videoDecision {
	data, _ := json.Marshal(map[string]string{"path": path})
	req, err := http.NewRequestWithContext(r.Context(), "POST", g.cfg.openlist+"/api/fs/get", bytes.NewReader(data))
	if err != nil {
		return videoDecision{outcome: outcomeFallback, stage: stageOpenList, reason: reasonRequest}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", g.cfg.token)
	req.Header.Set("User-Agent", r.UserAgent())
	res, err := g.api.Do(req)
	if err != nil {
		return videoDecision{outcome: outcomeFallback, stage: stageOpenList, reason: transportFailureReason(err)}
	}
	defer res.Body.Close()
	var body struct {
		Code int
		Data struct {
			RawURL string `json:"raw_url"`
		}
	}
	if res.StatusCode != http.StatusOK {
		return videoDecision{outcome: outcomeFallback, stage: stageOpenList, reason: reasonStatus, statusCode: res.StatusCode}
	}
	if json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&body) != nil {
		return videoDecision{outcome: outcomeFallback, stage: stageOpenList, reason: reasonJSON}
	}
	if body.Code != 200 {
		return videoDecision{outcome: outcomeFallback, stage: stageOpenList, reason: reasonAPI, apiCode: body.Code}
	}
	u, err := url.Parse(body.Data.RawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
		return videoDecision{outcome: outcomeFallback, stage: stageOpenList, reason: reasonURL}
	}
	return videoDecision{outcome: outcomeRedirect, stage: stageOpenList, rawURL: u.String()}
}

func (g *gateway) resolve(r *http.Request, path string) string {
	dec := g.resolveOpenList(r, path)
	if dec.outcome != outcomeRedirect {
		logOpenListFailure("", dec)
		return ""
	}
	return dec.rawURL
}

func (g *gateway) resolveVideo(r *http.Request, item string) videoDecision {
	path, dec := g.resolveMediaPath(r, item)
	if path == "" {
		return dec
	}
	dec = g.resolveOpenList(r, path)
	dec.itemFound = true
	return dec
}

func logEmbyLookupFailure(stage videoStage, reason fallbackReason, status int) {
	switch {
	case stage != "" && reason == reasonStatus:
		log.Printf("[video] emby_lookup_failed stage=%s reason=%s status=%d", stage, reason, status)
	case stage != "":
		log.Printf("[video] emby_lookup_failed stage=%s reason=%s", stage, reason)
	case reason == reasonStatus:
		log.Printf("[video] emby_lookup_failed reason=%s status=%d", reason, status)
	default:
		log.Printf("[video] emby_lookup_failed reason=%s", reason)
	}
}

func logOpenListFailure(item string, dec videoDecision) {
	switch {
	case dec.itemFound && item != "" && dec.reason == reasonStatus:
		log.Printf("[openlist] resolve_failed item=%s reason=%s status=%d", item, dec.reason, dec.statusCode)
	case dec.itemFound && item != "" && dec.reason == reasonAPI:
		log.Printf("[openlist] resolve_failed item=%s reason=%s code=%d", item, dec.reason, dec.apiCode)
	case dec.itemFound && item != "":
		log.Printf("[openlist] resolve_failed item=%s reason=%s", item, dec.reason)
	case dec.reason == reasonStatus:
		log.Printf("[openlist] resolve_failed reason=%s status=%d", dec.reason, dec.statusCode)
	case dec.reason == reasonAPI:
		log.Printf("[openlist] resolve_failed reason=%s code=%d", dec.reason, dec.apiCode)
	default:
		log.Printf("[openlist] resolve_failed reason=%s", dec.reason)
	}
}

func logVideoDecision(item string, dec videoDecision) {
	switch dec.outcome {
	case outcomeRedirect:
		log.Printf("[video] redirect item=%s", item)
	case outcomeFallback:
		if dec.stage == stageOpenList {
			logOpenListFailure(item, dec)
			return
		}
		switch dec.reason {
		case reasonRequest, reasonTimeout, reasonCanceled, reasonTransport, reasonStatus, reasonJSON:
			logEmbyLookupFailure(dec.stage, dec.reason, dec.statusCode)
		default:
			if dec.itemFound {
				log.Printf("[video] fallback item=%s stage=%s reason=%s", item, dec.stage, dec.reason)
			} else {
				log.Printf("[video] fallback stage=%s reason=%s", dec.stage, dec.reason)
			}
		}
	}
}

func (g *gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	plan := classifyRequest(r)
	if plan.kind == routePlaybackInfo && r.Method == "POST" && r.Body != nil {
		body, err := io.ReadAll(io.LimitReader(r.Body, 8<<20+1))
		r.Body = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(bytes.NewReader(body), r.Body), r.Body}
		var input struct {
			UserID string `json:"UserId"`
		}
		if err == nil && len(body) <= 8<<20 && json.Unmarshal(body, &input) == nil && input.UserID != "" {
			plan.playbackUserID = input.UserID
		}
	}
	r = r.WithContext(context.WithValue(r.Context(), requestPlanKey{}, &plan))
	plan.original = r
	if plan.kind == routeVideoDirect {
		// Authorize and classify through Emby before resolving the CDN URL.
		ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		decision := g.resolveVideo(r.Clone(ctx), plan.itemID)
		cancel()
		logVideoDecision(plan.itemID, decision)
		if decision.outcome == outcomeRedirect {
			w.Header().Set("Location", decision.rawURL)
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusFound)
			return
		}
	}
	g.proxy.ServeHTTP(w, r)
}

func runServer(ctx context.Context, s *http.Server) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		<-ctx.Done()
		shutdownCtx, stop := context.WithTimeout(context.Background(), 15*time.Second)
		defer stop()
		if err := s.Shutdown(shutdownCtx); err != nil {
			log.Printf("[server] shutdown_failed reason=timeout")
			s.Close()
		}
	}()
	err := s.ListenAndServe()
	cancel()
	<-done
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func main() {
	c, err := loadConfig()
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("[server] start port=%d", c.port)
	s := &http.Server{
		Addr:              fmt.Sprintf(":%d", c.port),
		Handler:           newGateway(c),
		ReadHeaderTimeout: 10 * time.Second,
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := runServer(ctx, s); err != nil {
		log.Fatal(err)
	}
}
