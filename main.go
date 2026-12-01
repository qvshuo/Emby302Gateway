package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

type config struct {
	emby, key, openlist, token string
	port                       int
}

type bytePool struct{ sync.Pool }

func (p *bytePool) Get() []byte  { return *p.Pool.Get().(*[]byte) }
func (p *bytePool) Put(b []byte) { p.Pool.Put(&b) }

type gateway struct {
	cfg                                          config
	emby                                         *url.URL
	embyBasePath                                 string
	openlistScheme, openlistHost, openlistPrefix string
	proxy                                        *httputil.ReverseProxy
	api                                          *http.Client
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

type callerInfo struct {
	query                   url.Values
	token, userID, deviceID string
}

type decision struct {
	rawURL, stage, reason string
	code                  int
	itemOK                bool
}

var (
	authParameter    = regexp.MustCompile(`(?i)(?:^|[\s,])(UserId|DeviceId|Token)=("[^"]*"|[^,\s]+)`)
	playerExpression = regexp.MustCompile(`mediaSource\.IsRemote\s*&&\s*"DirectPlay"\s*===\s*playMethod\s*\?\s*null\s*:\s*"anonymous"`)
	jsonTrue         = json.RawMessage("true")
	jsonFalse        = json.RawMessage("false")
)

func matchVideoAction(c, name string) bool {
	if len(c) == len(name) {
		return strings.EqualFold(c, name)
	}
	return len(c) > len(name)+1 && c[len(name)] == '.' && strings.EqualFold(c[:len(name)], name)
}

func classifyRoute(r *http.Request) (routeKind, string) {
	if r.Method != "GET" && r.Method != "POST" {
		return routePassthrough, ""
	}
	p := r.URL.Path
	if r.Method == "GET" && strings.HasSuffix(p, "/basehtmlplayer.js") {
		return routePlayerScript, ""
	}
	if len(p) >= 6 && strings.EqualFold(p[:5], "/emby") && p[5] == '/' {
		p = p[5:]
	}
	if len(p) == 0 || p[0] != '/' {
		return routePassthrough, ""
	}
	a, rest, ok1 := strings.Cut(p[1:], "/")
	b, c, ok2 := strings.Cut(rest, "/")
	if !ok1 || !ok2 || a == "" || b == "" || c == "" || strings.IndexByte(c, '/') >= 0 {
		return routePassthrough, ""
	}
	if strings.EqualFold(a, "items") && strings.EqualFold(c, "playbackinfo") {
		return routePlaybackInfo, b
	}
	if r.Method == "GET" && r.Header.Get("Upgrade") == "" && strings.EqualFold(a, "videos") {
		if matchVideoAction(c, "original") || (matchVideoAction(c, "stream") && strings.EqualFold(queryValue(r.URL.Query(), "Static"), "true")) {
			return routeVideoDirect, b
		}
	}
	return routePassthrough, ""
}

func loadConfig() (config, error) {
	c := config{emby: os.Getenv("EMBY_HOST"), key: os.Getenv("EMBY_API_KEY"), openlist: os.Getenv("OPENLIST_ADDR"), token: os.Getenv("OPENLIST_TOKEN"), port: 18096}
	for _, p := range []struct{ k, v string }{{"EMBY_HOST", c.emby}, {"EMBY_API_KEY", c.key}, {"OPENLIST_ADDR", c.openlist}, {"OPENLIST_TOKEN", c.token}} {
		if p.v == "" {
			return config{}, fmt.Errorf("missing env: %s", p.k)
		}
	}
	if v, ok := os.LookupEnv("PORT"); ok {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 65535 {
			return config{}, fmt.Errorf("invalid env: PORT must be an integer from 1 to 65535")
		}
		c.port = n
	}
	for _, p := range []struct {
		k string
		s *string
	}{{"EMBY_HOST", &c.emby}, {"OPENLIST_ADDR", &c.openlist}} {
		u, err := url.Parse(*p.s)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return config{}, fmt.Errorf("invalid env: %s must be an HTTP(S) base URL", p.k)
		}
		*p.s = strings.TrimRight(*p.s, "/")
	}
	return c, nil
}

func newGateway(c config) *gateway {
	emby, _ := url.Parse(c.emby)
	openlist, _ := url.Parse(c.openlist)
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DisableCompression = true
	transport.MaxIdleConnsPerHost = 16
	g := &gateway{
		cfg:            c,
		emby:           emby,
		embyBasePath:   strings.TrimRight(emby.Path, "/"),
		openlistScheme: openlist.Scheme,
		openlistHost:   openlist.Host,
		openlistPrefix: strings.TrimRight(openlist.Path, "/") + "/d/",
		api: &http.Client{
			Transport:     transport,
			Timeout:       15 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
	g.proxy = &httputil.ReverseProxy{
		Transport:  transport,
		BufferPool: &bytePool{sync.Pool{New: func() any { b := make([]byte, 32<<10); return &b }}},
		Rewrite: func(p *httputil.ProxyRequest) {
			p.SetURL(emby)
			p.Out.Host = p.In.Host
			p.Out.URL.RawQuery = p.In.URL.RawQuery
			p.SetXForwarded()
			if plan, _ := p.In.Context().Value(requestPlanKey{}).(*requestPlan); plan != nil {
				p.Out.Header.Set("Accept-Encoding", "identity")
			}
		},
		ModifyResponse: g.modifyResponse,
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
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

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func extractCaller(r *http.Request) callerInfo {
	q := r.URL.Query()
	info := callerInfo{
		query:    q,
		token:    firstNonEmpty(queryValue(q, "api_key"), queryValue(q, "X-Emby-Token"), r.Header.Get("X-Emby-Token")),
		userID:   queryValue(q, "UserId"),
		deviceID: firstNonEmpty(queryValue(q, "DeviceId"), queryValue(q, "X-Emby-Device-Id"), r.Header.Get("X-Emby-Device-Id")),
	}
	if info.token != "" && info.userID != "" && info.deviceID != "" {
		return info
	}
	for _, header := range []string{"Authorization", "X-Emby-Authorization"} {
		val := r.Header.Get(header)
		if val == "" {
			continue
		}
		for _, pair := range authParameter.FindAllStringSubmatch(val, -1) {
			v := strings.Trim(pair[2], `"`)
			switch {
			case info.token == "" && strings.EqualFold(pair[1], "Token"):
				info.token = v
			case info.userID == "" && strings.EqualFold(pair[1], "UserId"):
				info.userID = v
			case info.deviceID == "" && strings.EqualFold(pair[1], "DeviceId"):
				info.deviceID = v
			}
		}
	}
	return info
}

func (g *gateway) openlistPath(raw string) string {
	if !strings.Contains(raw, "://") {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || !strings.EqualFold(u.Scheme, g.openlistScheme) || !strings.EqualFold(u.Host, g.openlistHost) || !strings.HasPrefix(u.Path, g.openlistPrefix) || len(u.Path) == len(g.openlistPrefix) {
		return ""
	}
	return "/" + strings.TrimPrefix(u.Path, g.openlistPrefix)
}

func readBounded(r io.Reader, hint int64, limit int) ([]byte, error) {
	if hint > 0 {
		const maxPrealloc = 64 << 10
		capHint := min(int(min(hint, int64(limit)))+1, maxPrealloc)
		buf := bytes.NewBuffer(make([]byte, 0, capHint))
		_, err := io.Copy(buf, io.LimitReader(r, int64(limit)+1))
		return buf.Bytes(), err
	}
	return io.ReadAll(io.LimitReader(r, int64(limit)+1))
}

func drainAndClose(rc io.ReadCloser) {
	_, _ = io.Copy(io.Discard, io.LimitReader(rc, 64<<10))
	rc.Close()
}

func (g *gateway) modifyResponse(res *http.Response) error {
	plan, _ := res.Request.Context().Value(requestPlanKey{}).(*requestPlan)
	if plan == nil || res.StatusCode != http.StatusOK {
		return nil
	}
	if enc := res.Header.Get("Content-Encoding"); enc != "" && enc != "identity" {
		return nil
	}
	data, err := readBounded(res.Body, res.ContentLength, 8<<20)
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
	changed := false
	switch plan.kind {
	case routePlayerScript:
		modified = playerExpression.ReplaceAllFunc(data, func(original []byte) []byte {
			changed = true
			out := make([]byte, 0, len("mediaSource.XOpenListDirectStream?null:()")+len(original))
			out = append(out, "mediaSource.XOpenListDirectStream?null:("...)
			out = append(out, original...)
			return append(out, ')')
		})
	case routePlaybackInfo:
		modified, changed = g.playbackInfo(plan.original, data, plan.itemID, plan.playbackUserID)
	}
	res.Body = io.NopCloser(bytes.NewReader(modified))
	if changed {
		res.ContentLength = int64(len(modified))
		res.Header.Set("Content-Length", strconv.Itoa(len(modified)))
		for _, key := range []string{"ETag", "Last-Modified", "Content-MD5", "Digest"} {
			res.Header.Del(key)
		}
	}
	return nil
}

func (g *gateway) playbackInfo(r *http.Request, data []byte, item, bodyUser string) ([]byte, bool) {
	var body map[string]json.RawMessage
	if json.Unmarshal(data, &body) != nil {
		return data, false
	}
	var sources []json.RawMessage
	if json.Unmarshal(body["MediaSources"], &sources) != nil {
		return data, false
	}
	var caller callerInfo
	var hasCaller, hasSession, changed bool
	var session string
	for i, raw := range sources {
		var media struct {
			ID                         string `json:"Id"`
			Path                       string
			DirectStreamURL            string `json:"DirectStreamUrl"`
			IsRemote, IsInfiniteStream bool
			MediaStreams               []struct{ Type string }
		}
		if json.Unmarshal(raw, &media) != nil || !media.IsRemote || media.IsInfiniteStream || media.ID == "" || g.openlistPath(media.Path) == "" {
			continue
		}
		if len(media.MediaStreams) > 0 {
			video := false
			for _, stream := range media.MediaStreams {
				if strings.EqualFold(stream.Type, "Video") {
					video = true
					break
				}
			}
			if !video {
				continue
			}
		}
		var source map[string]json.RawMessage
		if json.Unmarshal(raw, &source) != nil {
			continue
		}
		if !hasCaller {
			caller = extractCaller(r)
			hasCaller = true
		}
		if !hasSession {
			_ = json.Unmarshal(body["PlaySessionId"], &session)
			hasSession = true
		}
		q := maps.Clone(caller.query)
		if queryValue(q, "api_key") == "" && queryValue(q, "X-Emby-Token") == "" {
			token := caller.token
			if token == "" {
				if upstream, err := url.Parse(media.DirectStreamURL); err == nil {
					uq := upstream.Query()
					token = firstNonEmpty(queryValue(uq, "api_key"), queryValue(uq, "X-Emby-Token"))
				}
			}
			if token != "" {
				setQuery(q, "api_key", token)
			}
		}
		setQuery(q, "MediaSourceId", media.ID)
		setQuery(q, "Static", "true")
		if user := firstNonEmpty(bodyUser, caller.userID); user != "" && queryValue(q, "UserId") == "" {
			setQuery(q, "UserId", user)
		}
		if caller.deviceID != "" && queryValue(q, "DeviceId") == "" && queryValue(q, "X-Emby-Device-Id") == "" {
			setQuery(q, "DeviceId", caller.deviceID)
		}
		if session != "" {
			setQuery(q, "PlaySessionId", session)
		}
		source["DirectStreamUrl"], _ = json.Marshal("/videos/" + url.PathEscape(item) + "/stream?" + q.Encode())
		source["SupportsDirectPlay"] = jsonTrue
		source["SupportsDirectStream"] = jsonTrue
		source["SupportsTranscoding"] = jsonFalse
		source["XOpenListDirectStream"] = jsonTrue
		for _, key := range []string{"TranscodingUrl", "TranscodingSubProtocol", "TranscodingContainer"} {
			delete(source, key)
		}
		sources[i], _ = json.Marshal(source)
		changed = true
	}
	if !changed {
		return data, false
	}
	body["MediaSources"], _ = json.Marshal(sources)
	modified, err := json.Marshal(body)
	if err != nil {
		return data, false
	}
	log.Printf("[playback] openlist_direct item=%s", item)
	return modified, true
}

func transportReason(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	default:
		return "transport"
	}
}

func (g *gateway) fetchEmbyJSON(r *http.Request, qSrc url.Values, path string, q url.Values, body any) (string, int) {
	u := *g.emby
	u.Path = g.embyBasePath + path
	u.RawPath = ""
	for _, key := range []string{"api_key", "X-Emby-Token"} {
		if value := queryValue(qSrc, key); value != "" {
			q.Set(key, value)
		}
	}
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(r.Context(), "GET", u.String(), nil)
	if err != nil {
		return "request", 0
	}
	req.Header = r.Header.Clone()
	req.Host = r.Host
	for _, key := range []string{"Range", "If-Range", "If-None-Match", "If-Modified-Since", "If-Match", "If-Unmodified-Since", "Forwarded", "X-Forwarded-For"} {
		req.Header.Del(key)
	}
	(&httputil.ProxyRequest{In: r, Out: req}).SetXForwarded()
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Accept-Encoding", "identity")
	res, err := g.api.Do(req)
	if err != nil {
		return transportReason(err), 0
	}
	defer drainAndClose(res.Body)
	if res.StatusCode != http.StatusOK {
		return "status", res.StatusCode
	}
	if json.NewDecoder(io.LimitReader(res.Body, 8<<20)).Decode(body) != nil {
		return "json", 0
	}
	return "", 0
}

func (g *gateway) resolveOpenList(r *http.Request, path string) decision {
	data, _ := json.Marshal(map[string]string{"path": path})
	req, err := http.NewRequestWithContext(r.Context(), "POST", g.cfg.openlist+"/api/fs/get", bytes.NewReader(data))
	if err != nil {
		return decision{stage: "openlist", reason: "request"}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", g.cfg.token)
	req.Header.Set("User-Agent", r.UserAgent())
	res, err := g.api.Do(req)
	if err != nil {
		return decision{stage: "openlist", reason: transportReason(err)}
	}
	defer drainAndClose(res.Body)
	var body struct {
		Code int
		Data struct {
			RawURL string `json:"raw_url"`
		}
	}
	if res.StatusCode != http.StatusOK {
		return decision{stage: "openlist", reason: "status", code: res.StatusCode}
	}
	if json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&body) != nil {
		return decision{stage: "openlist", reason: "json"}
	}
	if body.Code != 200 {
		return decision{stage: "openlist", reason: "api", code: body.Code}
	}
	u, err := url.Parse(body.Data.RawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
		return decision{stage: "openlist", reason: "url"}
	}
	return decision{rawURL: u.String(), stage: "openlist"}
}

func (g *gateway) resolveVideo(r *http.Request, item string) decision {
	caller := extractCaller(r)
	q := url.Values{"Ids": {item}, "Fields": {"Path,MediaSources"}}
	if caller.token != g.cfg.key {
		userID := caller.userID
		if userID == "" && caller.deviceID != "" {
			var sessions []struct {
				DeviceID string `json:"DeviceId"`
				UserID   string `json:"UserId"`
			}
			if reason, status := g.fetchEmbyJSON(r, caller.query, "/Sessions", url.Values{"DeviceId": {caller.deviceID}}, &sessions); reason != "" {
				return decision{stage: "auth", reason: reason, code: status}
			}
			for _, session := range sessions {
				if session.DeviceID == caller.deviceID {
					userID = session.UserID
					break
				}
			}
		}
		if userID == "" {
			return decision{stage: "auth", reason: "missing_identity"}
		}
		var user struct {
			ID     string `json:"Id"`
			Policy struct{ EnableMediaPlayback bool }
		}
		if reason, status := g.fetchEmbyJSON(r, caller.query, "/Users/"+url.PathEscape(userID), url.Values{}, &user); reason != "" {
			return decision{stage: "auth", reason: reason, code: status}
		}
		if !strings.EqualFold(user.ID, userID) {
			return decision{stage: "auth", reason: "user_unconfirmed"}
		}
		if !user.Policy.EnableMediaPlayback {
			return decision{stage: "auth", reason: "playback_disabled"}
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
	if reason, status := g.fetchEmbyJSON(r, caller.query, "/Items", q, &body); reason != "" {
		return decision{stage: "item", reason: reason, code: status}
	}
	if len(body.Items) != 1 {
		return decision{stage: "item", reason: "item_not_found"}
	}
	mediaItem := body.Items[0]
	if !strings.HasSuffix(strings.ToLower(mediaItem.Path), ".strm") || strings.EqualFold(mediaItem.MediaType, "Audio") {
		return decision{itemOK: true}
	}
	sourceID := queryValue(caller.query, "MediaSourceId")
	for _, source := range mediaItem.MediaSources {
		if sourceID != "" && source.ID != sourceID {
			continue
		}
		if !source.IsRemote || source.IsInfiniteStream {
			return decision{itemOK: true}
		}
		path := g.openlistPath(source.Path)
		if path == "" {
			return decision{stage: "source", reason: "openlist_mismatch", itemOK: true}
		}
		dec := g.resolveOpenList(r, path)
		dec.itemOK = true
		return dec
	}
	return decision{stage: "source", reason: "source_not_found", itemOK: true}
}

func (d decision) log(item string) {
	if d.rawURL != "" {
		log.Printf("[video] redirect item=%s", item)
		return
	}
	if d.reason == "" {
		return
	}
	var b strings.Builder
	if d.stage == "openlist" {
		b.WriteString("[openlist] resolve_failed")
		if d.itemOK && item != "" {
			b.WriteString(" item=")
			b.WriteString(item)
		}
	} else {
		switch d.reason {
		case "request", "timeout", "canceled", "transport", "status", "json":
			b.WriteString("[video] emby_lookup_failed")
			if d.stage != "" {
				b.WriteString(" stage=")
				b.WriteString(d.stage)
			}
		default:
			b.WriteString("[video] fallback")
			if d.itemOK {
				b.WriteString(" item=")
				b.WriteString(item)
			}
			b.WriteString(" stage=")
			b.WriteString(d.stage)
		}
	}
	b.WriteString(" reason=")
	b.WriteString(d.reason)
	if d.reason == "status" {
		b.WriteString(" status=")
		b.WriteString(strconv.Itoa(d.code))
	} else if d.stage == "openlist" && d.reason == "api" {
		b.WriteString(" code=")
		b.WriteString(strconv.Itoa(d.code))
	}
	log.Print(b.String())
}

func (g *gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	kind, itemID := classifyRoute(r)
	switch kind {
	case routePassthrough:
		g.proxy.ServeHTTP(w, r)
		return
	case routeVideoDirect:
		ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		dec := g.resolveVideo(r.Clone(ctx), itemID)
		cancel()
		dec.log(itemID)
		if dec.rawURL != "" {
			w.Header().Set("Location", dec.rawURL)
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusFound)
			return
		}
		g.proxy.ServeHTTP(w, r)
		return
	}
	plan := &requestPlan{kind: kind, itemID: itemID}
	if kind == routePlaybackInfo && r.Method == "POST" && r.Body != nil {
		body, err := readBounded(r.Body, 0, 8<<20)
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
	r = r.WithContext(context.WithValue(r.Context(), requestPlanKey{}, plan))
	plan.original = r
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
