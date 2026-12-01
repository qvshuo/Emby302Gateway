package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func callHandler(h http.Handler, method, path, ua, body string, headers http.Header) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if headers != nil {
		r.Header = headers.Clone()
	}
	if ua != "" {
		r.Header.Set("User-Agent", ua)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestConfig(t *testing.T) {
	for _, tc := range []struct{ key, value string }{
		{}, {"PORT", "0"}, {"PORT", "abc"}, {"PORT", "65536"},
		{"OPENLIST_ADDR", "ftp://host"}, {"EMBY_HOST", "not-a-url"},
		{"EMBY_API_KEY", ""}, {"OPENLIST_TOKEN", ""}, {"PORT", ""},
		{"EMBY_HOST", ""}, {"OPENLIST_ADDR", ""},
	} {
		t.Run(tc.key+"="+tc.value, func(t *testing.T) {
			for k, v := range map[string]string{
				"EMBY_HOST": "http://localhost:8096", "EMBY_API_KEY": "key",
				"OPENLIST_ADDR": "http://localhost:5244", "OPENLIST_TOKEN": "token",
			} {
				t.Setenv(k, v)
			}
			t.Setenv("PORT", "")
			if err := os.Unsetenv("PORT"); err != nil {
				t.Fatal(err)
			}
			if tc.key != "" {
				t.Setenv(tc.key, tc.value)
			}
			c, err := loadConfig()
			if tc.key == "" {
				if err != nil || c.port != 18096 {
					t.Fatal(c, err)
				}
			} else if err == nil {
				t.Fatal("invalid config accepted", tc.key)
			}
		})
	}
	t.Run("explicit", func(t *testing.T) {
		for k, v := range map[string]string{
			"EMBY_HOST": "http://localhost:8096/", "EMBY_API_KEY": "key",
			"OPENLIST_ADDR": "http://localhost:5244/", "OPENLIST_TOKEN": "token", "PORT": "19096",
		} {
			t.Setenv(k, v)
		}
		if c, err := loadConfig(); err != nil || c.port != 19096 || c.emby != "http://localhost:8096" {
			t.Fatal(c, err)
		}
	})
}

func TestClassifyRoute(t *testing.T) {
	for _, tc := range []struct {
		method, path string
		headers      http.Header
		want         routeKind
		itemID       string
	}{
		{"GET", "/Items/42/PlaybackInfo", nil, routePlaybackInfo, "42"},
		{"POST", "/Items/42/PlaybackInfo", nil, routePlaybackInfo, "42"},
		{"HEAD", "/Items/42/PlaybackInfo", nil, routePassthrough, ""},
		{"POST", "/emby/items/42/playbackinfo", nil, routePlaybackInfo, "42"},
		{"POST", "/emby/Items//PlaybackInfo", nil, routePassthrough, ""},
		{"POST", "/Items/42/PlaybackInfo/extra", nil, routePassthrough, ""},
		{"GET", "/web/basehtmlplayer.js", nil, routePlayerScript, ""},
		{"GET", "/web/modules/htmlvideoplayer/basehtmlplayer.js", nil, routePlayerScript, ""},
		{"HEAD", "/web/basehtmlplayer.js", nil, routePassthrough, ""},
		{"GET", "/videos/42/stream?Static=true", nil, routeVideoDirect, "42"},
		{"GET", "/emby/videos/42/stream.mkv?static=true", nil, routeVideoDirect, "42"},
		{"GET", "/videos/42/stream?static=false", nil, routePassthrough, ""},
		{"GET", "/videos/42/stream.?Static=true", nil, routePassthrough, ""},
		{"GET", "/videos/42/streaming?Static=true", nil, routePassthrough, ""},
		{"GET", "/videos/42/stream/Subtitles?Static=true", nil, routePassthrough, ""},
		{"GET", "/videos/42/original", nil, routeVideoDirect, "42"},
		{"GET", "/videos/42/original.mkv", nil, routeVideoDirect, "42"},
		{"GET", "/videos/42/original.", nil, routePassthrough, ""},
		{"GET", "/videos/42/stream?Static=true", http.Header{"Upgrade": {"websocket"}}, routePassthrough, ""},
		{"HEAD", "/videos/42/stream?Static=true", nil, routePassthrough, ""},
		{"POST", "/videos/42/stream?Static=true", nil, routePassthrough, ""},
		{"GET", "/System/Info", nil, routePassthrough, ""},
	} {
		r := httptest.NewRequest(tc.method, tc.path, nil)
		if tc.headers != nil {
			r.Header = tc.headers.Clone()
		}
		if got, id := classifyRoute(r); got != tc.want || id != tc.itemID {
			t.Errorf("%s %s = (%v, %q), want (%v, %q)", tc.method, tc.path, got, id, tc.want, tc.itemID)
		}
	}
}

func TestOpenlistPath(t *testing.T) {
	g := newGateway(config{"http://emby", "client", "https://openlist.example:5244", "token", 18096})
	for input, want := range map[string]string{
		"https://openlist.example:5244/d/115/a%20b": "/115/a b",
		"https://other.example:5244/d/a":            "",
		"http://openlist.example:5244/d/a":          "",
		"https://openlist.example:5244/d/":          "",
		"https://openlist.example:5244/d/a%ZZ":      "",
		"/d/115/a":                                  "",
		"https://user@openlist.example:5244/d/a":    "",
	} {
		if got := g.openlistPath(input); got != want {
			t.Errorf("%q: got %q, want %q", input, got, want)
		}
	}
}

func TestExtractCaller(t *testing.T) {
	for _, header := range []string{"Authorization", "X-Emby-Authorization"} {
		for _, value := range []string{
			`Emby UserId="user", DeviceId="device", Token="caller"`,
			`Emby UserId=user,DeviceId=device,Token=caller`,
			`Emby UserId=user, DeviceId="device", Token=caller`,
		} {
			r := httptest.NewRequest("GET", "/", nil)
			r.Header.Set(header, value)
			c := extractCaller(r)
			if c.userID != "user" || c.deviceID != "device" || c.token != "caller" {
				t.Errorf("%s %s: got %+v", header, value, c)
			}
		}
	}
	r := httptest.NewRequest("GET", "/?api_key=query-token&X-Emby-Device-Id=qdev", nil)
	r.Header.Set("X-Emby-Token", "header-token")
	r.Header.Set("Authorization", `Emby Token="auth-token", DeviceId="hdev"`)
	c := extractCaller(r)
	if c.token != "query-token" || c.deviceID != "qdev" {
		t.Fatalf("unexpected precedence: %+v", c)
	}
	r2 := httptest.NewRequest("GET", "/?Token=ignored-query-token", nil)
	if c2 := extractCaller(r2); c2.token != "" {
		t.Fatalf("query Token must not be accepted: %+v", c2)
	}
}

func TestReadBounded(t *testing.T) {
	got, err := readBounded(strings.NewReader("hello"), 5, 10)
	if err != nil || string(got) != "hello" {
		t.Fatalf("normal read: got=%q err=%v", got, err)
	}
	got, err = readBounded(strings.NewReader("hello"), 8<<20, 8<<20)
	if err != nil || string(got) != "hello" {
		t.Fatalf("huge hint read: got=%q err=%v", got, err)
	}
	got, err = readBounded(strings.NewReader("0123456789"), 10, 5)
	if err != nil || len(got) != 6 || string(got) != "012345" {
		t.Fatalf("limit truncation: got=%q len=%d err=%v", got, len(got), err)
	}
}

func TestPlaybackInfo(t *testing.T) {
	g := newGateway(config{"http://emby", "configured-admin-key", "http://openlist", "token", 18096})

	t.Run("credentials precedence", func(t *testing.T) {
		for _, tc := range []struct{ name, query, header, value, upstream, want string }{
			{"query", "?api_key=query-token", "X-Emby-Token", "header-token", "upstream-token", "query-token"},
			{"header", "", "X-Emby-Token", "header-token", "upstream-token", "header-token"},
			{"authorization", "", "Authorization", `Emby Token="authorization-token"`, "upstream-token", "authorization-token"},
			{"emby authorization", "", "X-Emby-Authorization", `Emby Token="emby-token"`, "upstream-token", "emby-token"},
			{"unquoted authorization", "", "Authorization", `Emby Token=authorization-token`, "upstream-token", "authorization-token"},
			{"unquoted emby authorization", "", "X-Emby-Authorization", `Emby Token=emby-token`, "upstream-token", "emby-token"},
			{"upstream", "", "", "", "upstream-token", "upstream-token"},
			{"no credentials", "", "", "", "", ""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				r := httptest.NewRequest("POST", "http://gateway/Items/42/PlaybackInfo"+tc.query, nil)
				if tc.header != "" {
					r.Header.Set(tc.header, tc.value)
				}
				data, _ := json.Marshal(map[string]any{"MediaSources": []any{map[string]any{"Id": "source", "Path": "http://openlist/d/movie.mp4", "IsRemote": true, "DirectStreamUrl": "/videos/42/stream?api_key=" + tc.upstream}}})
				result, changed := g.playbackInfo(r, data, "42", "")
				if !changed {
					t.Fatal("expected rewrite")
				}
				var body struct {
					MediaSources []struct{ DirectStreamUrl string }
				}
				if err := json.Unmarshal(result, &body); err != nil {
					t.Fatal(err)
				}
				u, _ := url.Parse(body.MediaSources[0].DirectStreamUrl)
				if u.Query().Get("api_key") != tc.want {
					t.Fatalf("got token=%q, want=%q", u.Query().Get("api_key"), tc.want)
				}
				if strings.Contains(string(result), g.cfg.key) {
					t.Fatal("configured key leaked")
				}
			})
		}
	})

	t.Run("parameter deduplication and audio unchanged", func(t *testing.T) {
		r := httptest.NewRequest("POST", "/emby/Items/42/PlaybackInfo?API_KEY=&mediasourceid=old&static=false&playsessionid=old&userid=user", nil)
		r.Header.Set("X-Emby-Token", "header-token")
		body := []byte(`{"PlaySessionId":"current","MediaSources":[{"Id":"source","IsRemote":true,"Path":"http://openlist/d/movie.mp4"}]}`)
		res, changed := g.playbackInfo(r, body, "42", "")
		if !changed {
			t.Fatal("expected rewrite")
		}
		var parsed struct {
			MediaSources []struct {
				DirectStreamURL string `json:"DirectStreamUrl"`
			}
		}
		if err := json.Unmarshal(res, &parsed); err != nil {
			t.Fatal(err)
		}
		u, _ := url.Parse(parsed.MediaSources[0].DirectStreamURL)
		for key, want := range map[string]string{"api_key": "header-token", "MediaSourceId": "source", "Static": "true", "PlaySessionId": "current"} {
			count := 0
			for name, values := range u.Query() {
				if strings.EqualFold(name, key) {
					count++
					if len(values) != 1 || values[0] != want {
						t.Errorf("%s: %v, want=%s", name, values, want)
					}
				}
			}
			if count != 1 {
				t.Errorf("%s occurs %d times", key, count)
			}
		}
		audioBody := []byte(`{ "MediaSources": [{"Id":"audio","IsRemote":true,"Path":"http://openlist/d/song.mp3","MediaStreams":[{"Type":"Audio"}],"SupportsTranscoding":true}] }`)
		if got, ok := g.playbackInfo(r, audioBody, "audio", ""); ok || !bytes.Equal(got, audioBody) {
			t.Fatal("audio PlaybackInfo mutated")
		}
	})

	t.Run("base path and body/header identity", func(t *testing.T) {
		for _, prefix := range []string{"", "/emby"} {
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/base"+prefix+"/Items/42/PlaybackInfo" || r.Header.Get("Accept-Encoding") != "identity" {
					t.Errorf("unexpected upstream req: path=%s enc=%s", r.URL.Path, r.Header.Get("Accept-Encoding"))
				}
				io.WriteString(w, `{"MediaSources":[{"Id":"source","Path":"http://openlist/d/movie.mp4","IsRemote":true}]}`)
			}))
			gw := newGateway(config{backend.URL + "/base", "admin-key", "http://openlist", "token", 18096})
			w := callHandler(gw, "POST", "http://gateway"+prefix+"/Items/42/PlaybackInfo", "ua", `{"UserId":"body-user"}`, http.Header{"X-Emby-Token": {"caller-token"}})
			backend.Close()
			var body struct {
				MediaSources []struct {
					DirectStreamUrl       string
					XOpenListDirectStream bool
				}
			}
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			s := body.MediaSources[0]
			u, _ := url.Parse(s.DirectStreamUrl)
			if !s.XOpenListDirectStream || u.Path != "/videos/42/stream" || u.Query().Get("api_key") != "caller-token" || u.Query().Get("UserId") != "body-user" {
				t.Fatalf("unexpected stream URL: %+v", s)
			}
		}
	})
}

type mockGatewayEnv struct {
	g             *gateway
	emby          *httptest.Server
	openlist      *httptest.Server
	queries       atomic.Int32
	resolves      atomic.Int32
	itemLookups   atomic.Int32
	openlistMode  atomic.Value
	embyBlock     atomic.Bool
	openlistBlock atomic.Bool
	condHeaderHit atomic.Bool
	mu            sync.Mutex
	lastQuery     string
	lastBody      string
	lastEncoding  string
	untouched     string
}

func newMockGatewayEnv(t *testing.T) *mockGatewayEnv {
	t.Helper()
	env := &mockGatewayEnv{
		untouched: `{"MediaSources":[{"Id":"other","Path":"https://other.example/d/a.mkv","IsRemote":true,"SupportsTranscoding":true}],"Extra":9007199254740993}`,
	}
	env.openlistMode.Store("ok")

	env.openlist = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		env.resolves.Add(1)
		reqBody, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(reqBody))
		if env.openlistBlock.Load() {
			<-r.Context().Done()
			return
		}
		if r.Method != "POST" || r.Header.Get("Authorization") != "secret-openlist-token" {
			t.Error("OpenList request")
		}
		var body map[string]string
		if json.NewDecoder(r.Body).Decode(&body) != nil || body["path"] != "/115/a b.mkv" {
			t.Error("OpenList path", body["path"])
		}
		if r.UserAgent() == "fail" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		switch env.openlistMode.Load().(string) {
		case "status":
			w.WriteHeader(http.StatusBadGateway)
			io.WriteString(w, "secret-openlist-body")
		case "json":
			io.WriteString(w, "secret-invalid-json")
		case "api":
			io.WriteString(w, `{"code":403,"message":"secret-openlist-msg"}`)
		case "url":
			io.WriteString(w, `{"code":200,"data":{"raw_url":"https://secret:password@example.com/?token=secret"}}`)
		default:
			json.NewEncoder(w).Encode(map[string]any{"code": 200, "data": map[string]string{"raw_url": "https://cdn.example/secret-movie?ua=" + url.QueryEscape(r.UserAgent())}})
		}
	}))
	t.Cleanup(env.openlist.Close)

	openlistURL := env.openlist.URL
	playback := fmt.Sprintf(`{"PlaySessionId":"session","Extra":9007199254740993,"MediaSources":[{"Id":"remote","Path":%q,"IsRemote":true,"TranscodingUrl":"old","Unknown":9007199254740993},{"Id":"local","Path":"/mnt/a.mkv","IsRemote":false,"SupportsTranscoding":true},{"Id":"other","Path":"https://other.example/d/a.mkv","IsRemote":true,"SupportsTranscoding":true},{"Id":"live","Path":%q,"IsRemote":true,"IsInfiniteStream":true,"SupportsTranscoding":true}]}`, openlistURL+"/d/115/a%20b.mkv", openlistURL+"/d/115/a%20b.mkv")

	checkCondHeaders := func(r *http.Request) {
		for _, h := range []string{"If-None-Match", "If-Modified-Since", "If-Match", "If-Unmodified-Since"} {
			if r.Header.Get(h) != "" {
				env.condHeaderHit.Store(true)
			}
		}
	}

	env.emby = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Upstream", "yes")
		w.Header().Set("Set-Cookie", "session=kept")
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/Users/user":
			checkCondHeaders(r)
			if r.Header.Get("X-Emby-Token") == "blocked" {
				io.WriteString(w, `{"Id":"user","Policy":{"EnableMediaPlayback":false}}`)
				return
			}
			io.WriteString(w, `{"Id":"user","Policy":{"EnableMediaPlayback":true}}`)
		case "/Users/mismatch":
			io.WriteString(w, `{"Id":"other-user","Policy":{"EnableMediaPlayback":true}}`)
		case "/Users/empty":
			io.WriteString(w, `{"Id":"","Policy":{"EnableMediaPlayback":true}}`)
		case "/Sessions":
			checkCondHeaders(r)
			io.WriteString(w, `[{"DeviceId":"device","UserId":"user"}]`)
		case "/Items":
			checkCondHeaders(r)
			env.queries.Add(1)
			env.itemLookups.Add(1)
			if env.embyBlock.Load() {
				<-r.Context().Done()
				return
			}
			if r.URL.Query().Get("api_key") != "client" && r.URL.Query().Get("api_key") != "member" && r.Header.Get("X-Emby-Token") != "client" && r.Header.Get("X-Emby-Token") != "member" && r.Header.Get("X-Emby-Token") != "blocked" && !strings.Contains(r.Header.Get("Authorization"), `Token="client"`) {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			item := r.URL.Query().Get("Ids")
			switch item {
			case "query-error":
				w.WriteHeader(http.StatusInternalServerError)
				io.WriteString(w, "secret-emby-err")
				return
			case "malformed":
				io.WriteString(w, "secret-invalid-json")
				return
			case "missing-item":
				io.WriteString(w, `{"Items":[]}`)
				return
			}
			mediaType, itemPath := "Video", "/library/"+item+".strm"
			isRemote, infinite, path := true, false, openlistURL+"/d/115/a%20b.mkv"
			switch item {
			case "non-strm":
				itemPath = "/library/movie.mkv"
			case "audio":
				mediaType = "Audio"
			case "local":
				isRemote, path = false, "/mnt/a.mkv"
			case "other":
				path = "https://other.example/d/a.mkv"
			case "live":
				infinite = true
			case "relative":
				path = "/d/115/a.mkv"
			}
			json.NewEncoder(w).Encode(map[string]any{"Items": []any{map[string]any{"Path": itemPath, "MediaType": mediaType, "MediaSources": []any{map[string]any{"Id": "remote", "Path": path, "IsRemote": isRemote, "IsInfiniteStream": infinite}}}}})
		case "/Items/42/PlaybackInfo", "/emby/Items/42/PlaybackInfo":
			b, _ := io.ReadAll(r.Body)
			env.mu.Lock()
			env.lastBody, env.lastQuery, env.lastEncoding = string(b), r.URL.RawQuery, r.Header.Get("Accept-Encoding")
			env.mu.Unlock()
			if r.URL.Query().Get("encoded") == "gzip" {
				w.Header().Set("Content-Encoding", "gzip")
				io.WriteString(w, "raw-compressed-bytes")
				return
			}
			w.Header().Set("ETag", "original")
			io.WriteString(w, playback)
		case "/Items/other/PlaybackInfo":
			w.Header().Set("ETag", "unchanged")
			io.WriteString(w, env.untouched)
		case "/Items/bad/PlaybackInfo":
			w.Header().Set("ETag", "unchanged")
			io.WriteString(w, "{invalid")
		case "/System/Info":
			io.WriteString(w, `{"HttpServerPortNumber":8096}`)
		case "/web/basehtmlplayer.js":
			w.Header().Set("Content-Type", "application/javascript")
			io.WriteString(w, `mediaSource.IsRemote&&"DirectPlay"===playMethod?null:"anonymous"`)
		case "/redirect":
			w.Header().Set("Location", "/original-location")
			w.WriteHeader(http.StatusFound)
		case "/echo":
			b, _ := io.ReadAll(r.Body)
			env.mu.Lock()
			env.lastQuery, env.lastEncoding = r.URL.RawQuery, r.Header.Get("Accept-Encoding")
			env.mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			w.Write(b)
		default:
			if r.Header.Get("X-Emby-Token") == "blocked" {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			if r.Header.Get("X-Emby-Token") != "client" && r.URL.Query().Get("api_key") != "client" && !strings.Contains(r.Header.Get("Authorization"), `Token="client"`) {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "video/test")
			w.Header().Set("Content-Range", "bytes 0-7/100")
			w.WriteHeader(http.StatusPartialContent)
			if r.Method != "HEAD" {
				io.WriteString(w, "upstream")
			}
		}
	}))
	t.Cleanup(env.emby.Close)
	env.g = newGateway(config{env.emby.URL, "client", env.openlist.URL, "secret-openlist-token", 18096})
	return env
}

func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(prev) })
	return &buf
}

func assertNoSecrets(t *testing.T, logs string) {
	t.Helper()
	for _, forbidden := range []string{"secret-openlist-token", "secret-openlist-body", "secret-openlist-msg", "secret-invalid-json", "secret-emby-err", "secret-movie", "secret-untrusted-item", "password@example.com"} {
		if strings.Contains(logs, forbidden) {
			t.Fatalf("secret %q leaked in log: %s", forbidden, logs)
		}
	}
}

type failingTransport struct{}

func (failingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, fmt.Errorf("failed URL https://upstream/?api_key=secret")
}

func TestProxyPreservation(t *testing.T) {
	env := newMockGatewayEnv(t)
	logs := captureLogs(t)

	for _, prefix := range []string{"", "/emby"} {
		w := callHandler(env.g, "POST", prefix+"/Items/42/PlaybackInfo?api_key=client&custom=a%20b", "ua", "request", nil)
		env.mu.Lock()
		rb, rq, re := env.lastBody, env.lastQuery, env.lastEncoding
		env.mu.Unlock()
		if w.Code != 200 || rb != "request" || rq != "api_key=client&custom=a%20b" || re != "identity" || w.Header().Get("X-Upstream") != "yes" || w.Header().Get("Set-Cookie") == "" || w.Header().Get("ETag") != "" {
			t.Fatal("request or response headers changed incorrectly")
		}
		var b map[string]json.RawMessage
		if json.Unmarshal(w.Body.Bytes(), &b) != nil || string(b["Extra"]) != "9007199254740993" {
			t.Fatal("number precision lost")
		}
		var ss []map[string]json.RawMessage
		json.Unmarshal(b["MediaSources"], &ss)
		if string(ss[0]["SupportsTranscoding"]) != "false" || ss[0]["TranscodingUrl"] != nil || string(ss[0]["Unknown"]) != "9007199254740993" {
			t.Fatal(ss[0])
		}
		var stream string
		json.Unmarshal(ss[0]["DirectStreamUrl"], &stream)
		if res := callHandler(env.g, "GET", "/emby"+stream, "webclient", "", nil); res.Code != http.StatusFound {
			t.Fatalf("client-resolved stream status=%d", res.Code)
		}
		for _, s := range ss[1:] {
			if string(s["SupportsTranscoding"]) != "true" || s["DirectStreamUrl"] != nil {
				t.Fatal("non-target mutated")
			}
		}
	}
	for path, want := range map[string]string{"/Items/other/PlaybackInfo": env.untouched, "/Items/bad/PlaybackInfo": "{invalid", "/System/Info": `{"HttpServerPortNumber":8096}`} {
		w := callHandler(env.g, "GET", path, "ua", "", nil)
		if w.Body.String() != want || (strings.Contains(path, "PlaybackInfo") && w.Header().Get("ETag") != "unchanged") {
			t.Fatal(path, w.Body.String())
		}
	}
	if w := callHandler(env.g, "GET", "/Items/42/PlaybackInfo?encoded=gzip", "ua", "", nil); w.Body.String() != "raw-compressed-bytes" {
		t.Fatalf("compressed response modified: %q", w.Body.String())
	}
	callHandler(env.g, "HEAD", "/Items/42/PlaybackInfo", "ua", "", http.Header{"Accept-Encoding": {"gzip"}})
	env.mu.Lock()
	re := env.lastEncoding
	env.mu.Unlock()
	if re != "gzip" {
		t.Fatal("HEAD encoding changed")
	}
	if w := callHandler(env.g, "GET", "/web/basehtmlplayer.js", "ua", "", nil); !strings.Contains(w.Body.String(), "XOpenListDirectStream") {
		t.Fatal("player patch missing")
	}
	if w := callHandler(env.g, "GET", "/redirect", "ua", "", nil); w.Code != 302 || w.Header().Get("Location") != "/original-location" {
		t.Fatal("redirect followed")
	}
	if w := callHandler(env.g, "POST", "/echo?x=a%20b&x=c%2Fd", "ua", "body", http.Header{"Accept-Encoding": {"gzip"}}); w.Code != 201 || w.Body.String() != "body" || env.lastQuery != "x=a%20b&x=c%2Fd" || env.lastEncoding != "gzip" {
		t.Fatal("echo failed")
	}
	if w := callHandler(env.g, "GET", "/videos/local/original?api_key=client", "ua", "", http.Header{"Range": {"bytes=0-7"}}); w.Code != 206 || w.Header().Get("Content-Range") != "bytes 0-7/100" {
		t.Fatal("Range failed")
	}

	gw := newGateway(config{env.emby.URL, "client", env.openlist.URL, "token", 18096})
	gw.proxy.Transport = failingTransport{}
	logs.Reset()
	w := callHandler(gw, "GET", "/System/Info?api_key=secret", "", "", nil)
	if w.Code != http.StatusBadGateway || !strings.Contains(logs.String(), "proxy_failed") || strings.Contains(logs.String(), "secret") {
		t.Fatalf("status=%d log=%s", w.Code, logs.String())
	}
}

func TestVideoRedirectAndAuth(t *testing.T) {
	env := newMockGatewayEnv(t)
	_ = captureLogs(t)

	before := env.resolves.Load()
	for _, ua := range []string{"one", "one", "two"} {
		w := callHandler(env.g, "GET", "/videos/42/stream.mkv?Static=true&MediaSourceId=remote&api_key=client", ua, "", nil)
		if w.Code != 302 || w.Header().Get("Location") != "https://cdn.example/secret-movie?ua="+ua || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatal(w.Code, w.Header().Get("Location"))
		}
	}
	if env.resolves.Load() != before+3 {
		t.Fatal("must resolve per request")
	}

	// Conditional headers on client request must be stripped from Emby /Users and /Items probes.
	condHeaders := http.Header{
		"X-Emby-Token":        {"member"},
		"If-None-Match":       {`"etag-1"`},
		"If-Modified-Since":   {"Mon, 01 Jan 2024 00:00:00 GMT"},
		"If-Match":            {`"etag-2"`},
		"If-Unmodified-Since": {"Mon, 01 Jan 2024 00:00:00 GMT"},
	}
	if w := callHandler(env.g, "GET", "/videos/42/stream?Static=true&UserId=user", "cond", "", condHeaders); w.Code != 302 || env.condHeaderHit.Load() {
		t.Fatalf("conditional header leaked or redirect failed: status=%d hit=%v", w.Code, env.condHeaderHit.Load())
	}

	// ?Token=<admin-key> must NOT bypass /Users auth.
	if dec := env.g.resolveVideo(httptest.NewRequest("GET", "/videos/42/stream?Static=true&Token=client", nil), "42"); dec.stage != "auth" || dec.reason != "missing_identity" {
		t.Fatalf("query Token bypassed auth: %+v", dec)
	}

	for _, headers := range []http.Header{
		{"X-Emby-Token": {"client"}},
		{"Authorization": {`Emby Client="Test", Token="client"`}},
		{"X-Emby-Token": {"member"}, "Authorization": {`Emby UserId="user"`}},
		{"X-Emby-Token": {"member"}, "Authorization": {`Emby DeviceId="device"`}},
		{"X-Emby-Token": {"member"}, "X-Emby-Device-Id": {"device"}},
	} {
		w := callHandler(env.g, "POST", "/emby/Items/42/PlaybackInfo", "identity", `{}`, headers)
		var resp struct {
			MediaSources []struct{ DirectStreamUrl string }
		}
		json.Unmarshal(w.Body.Bytes(), &resp)
		if res := callHandler(env.g, "GET", "/emby"+resp.MediaSources[0].DirectStreamUrl, "identity", "", nil); res.Code != 302 {
			t.Fatalf("player follow-up status=%d headers=%v", res.Code, headers)
		}
	}

	for _, tc := range []struct {
		path    string
		headers http.Header
		status  int
	}{
		{"/videos/42/stream?static=true&api_key=client", nil, 302},
		{"/videos/42/stream?Static=true&userid=user", http.Header{"X-Emby-Token": {"member"}}, 302},
		{"/videos/42/stream?Static=true&deviceId=device", http.Header{"X-Emby-Token": {"member"}}, 302},
		{"/videos/42/stream?Static=true&X-Emby-Device-Id=device", http.Header{"X-Emby-Token": {"member"}}, 302},
		{"/videos/42/stream?Static=true", http.Header{"X-Emby-Token": {"member"}, "X-Emby-Device-Id": {"device"}}, 302},
		{"/videos/42/stream?Static=true", nil, 401},
		{"/videos/42/stream?Static=true&api_key=invalid", nil, 401},
	} {
		if w := callHandler(env.g, "GET", tc.path, "variants", "", tc.headers); w.Code != tc.status {
			t.Errorf("%s: status=%d, want=%d", tc.path, w.Code, tc.status)
		}
	}

	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if w := callHandler(env.g, "GET", "/videos/42/stream?Static=true&api_key=client", "one", "", nil); w.Code != 302 {
				t.Error(w.Code)
			}
		}()
	}
	wg.Wait()
}

func TestVideoFallbacksAndDiagnostics(t *testing.T) {
	env := newMockGatewayEnv(t)
	logs := captureLogs(t)

	t.Run("silent passthroughs", func(t *testing.T) {
		before := env.resolves.Load()
		for _, item := range []string{"non-strm", "audio", "local", "live"} {
			logs.Reset()
			w := callHandler(env.g, "GET", "/videos/"+item+"/original?api_key=client", "ua", "", nil)
			if w.Code != 206 || w.Body.String() != "upstream" || logs.Len() != 0 {
				t.Fatalf("%s: code=%d logs=%q", item, w.Code, logs.String())
			}
		}
		for _, p := range []string{"/videos/42/stream?Static=false&api_key=client", "/videos/42/stream?VideoCodec=h264&api_key=client", "/videos/42/streaming?api_key=client", "/videos/42/stream/Subtitles?api_key=client", "/videos/42/master.m3u8?api_key=client", "/Items/42/Download?api_key=client", "/Audio/42/stream?api_key=client"} {
			logs.Reset()
			if w := callHandler(env.g, "GET", p, "ua", "", nil); w.Code != 206 || logs.Len() != 0 {
				t.Fatalf("%s: code=%d logs=%q", p, w.Code, logs.String())
			}
		}
		if w := callHandler(env.g, "HEAD", "/videos/42/stream?api_key=client", "ua", "", nil); w.Code != 206 || env.resolves.Load() != before {
			t.Fatal("HEAD touched OpenList")
		}
		beforeQ := env.queries.Load()
		callHandler(env.g, "POST", "/videos/42/stream?api_key=client", "ua", "request", nil)
		if env.queries.Load() != beforeQ {
			t.Fatal("POST intercepted")
		}
	})

	t.Run("actionable fallbacks", func(t *testing.T) {
		for _, tc := range []struct {
			name, path, ua, mode, wantStage, wantReason, wantLog string
			headers                                              http.Header
			noItemLookup                                         bool
		}{
			{"missing identity", "/videos/secret-untrusted-item/stream?Static=true", "ua", "ok", "auth", "missing_identity", "[video] fallback stage=auth reason=missing_identity", nil, true},
			{"user empty", "/videos/42/stream?Static=true&UserId=empty&api_key=member", "ua", "ok", "auth", "user_unconfirmed", "[video] fallback stage=auth reason=user_unconfirmed", nil, true},
			{"user mismatch", "/videos/42/stream?Static=true&UserId=mismatch&api_key=member", "ua", "ok", "auth", "user_unconfirmed", "[video] fallback stage=auth reason=user_unconfirmed", nil, true},
			{"playback disabled", "/videos/42/stream?Static=true&UserId=user", "ua", "ok", "auth", "playback_disabled", "[video] fallback stage=auth reason=playback_disabled", http.Header{"X-Emby-Token": {"blocked"}}, true},
			{"item not found", "/videos/missing-item/stream?Static=true&api_key=client", "ua", "ok", "item", "item_not_found", "[video] fallback stage=item reason=item_not_found", nil, false},
			{"emby status", "/videos/query-error/stream?Static=true&api_key=client", "ua", "ok", "item", "status", "[video] emby_lookup_failed stage=item reason=status status=500", nil, false},
			{"emby json", "/videos/malformed/stream?Static=true&api_key=client", "ua", "ok", "item", "json", "[video] emby_lookup_failed stage=item reason=json", nil, false},
			{"source not found", "/videos/42/stream?Static=true&MediaSourceId=missing&api_key=client", "ua", "ok", "source", "source_not_found", "[video] fallback item=42 stage=source reason=source_not_found", nil, false},
			{"openlist mismatch other", "/videos/other/stream?Static=true&api_key=client", "ua", "ok", "source", "openlist_mismatch", "[video] fallback item=other stage=source reason=openlist_mismatch", nil, false},
			{"openlist mismatch relative", "/videos/relative/stream?Static=true&api_key=client", "ua", "ok", "source", "openlist_mismatch", "[video] fallback item=relative stage=source reason=openlist_mismatch", nil, false},
			{"openlist 503", "/videos/42/stream?Static=true&api_key=client", "fail", "ok", "openlist", "status", "[openlist] resolve_failed item=42 reason=status status=503", nil, false},
			{"openlist status", "/videos/42/stream?Static=true&api_key=client", "ua", "status", "openlist", "status", "[openlist] resolve_failed item=42 reason=status status=502", nil, false},
			{"openlist json", "/videos/42/stream?Static=true&api_key=client", "ua", "json", "openlist", "json", "[openlist] resolve_failed item=42 reason=json", nil, false},
			{"openlist api", "/videos/42/stream?Static=true&api_key=client", "ua", "api", "openlist", "api", "[openlist] resolve_failed item=42 reason=api code=403", nil, false},
			{"openlist url", "/videos/42/stream?Static=true&api_key=client", "ua", "url", "openlist", "url", "[openlist] resolve_failed item=42 reason=url", nil, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				env.openlistMode.Store(tc.mode)
				beforeLookups := env.itemLookups.Load()
				req := httptest.NewRequest("GET", tc.path, nil)
				if tc.headers != nil {
					req.Header = tc.headers.Clone()
				}
				req.Header.Set("User-Agent", tc.ua)
				item := strings.Split(strings.TrimPrefix(req.URL.Path, "/videos/"), "/")[0]
				dec := env.g.resolveVideo(req, item)
				if dec.stage != tc.wantStage || dec.reason != tc.wantReason || dec.rawURL != "" {
					t.Fatalf("got %+v, want stage=%s reason=%s", dec, tc.wantStage, tc.wantReason)
				}
				if tc.noItemLookup && env.itemLookups.Load() != beforeLookups {
					t.Fatal("unconfirmed identity triggered /Items lookup")
				}
				logs.Reset()
				w := callHandler(env.g, "GET", tc.path, tc.ua, "", tc.headers)
				if w.Code == http.StatusFound {
					t.Fatal("unexpected 302 redirect")
				}
				logged := strings.TrimSpace(logs.String())
				if strings.Count(logged, "\n") != 0 || !strings.Contains(logged, tc.wantLog) {
					t.Fatalf("log=%q, want single line %q", logged, tc.wantLog)
				}
				assertNoSecrets(t, logged)
			})
		}
	})

	t.Run("timeouts and transport", func(t *testing.T) {
		env.openlistMode.Store("ok")
		env.embyBlock.Store(true)
		ctx1, cancel1 := context.WithTimeout(context.Background(), 15*time.Millisecond)
		dec1 := env.g.resolveVideo(httptest.NewRequest("GET", "/videos/42/stream?Static=true&api_key=client", nil).WithContext(ctx1), "42")
		cancel1()
		env.embyBlock.Store(false)
		logs.Reset()
		dec1.log("42")
		if dec1.stage != "item" || dec1.reason != "timeout" || !strings.Contains(logs.String(), "[video] emby_lookup_failed stage=item reason=timeout") {
			t.Fatalf("emby timeout: %+v log=%s", dec1, logs.String())
		}

		env.openlistBlock.Store(true)
		ctx2, cancel2 := context.WithTimeout(context.Background(), 15*time.Millisecond)
		dec2 := env.g.resolveVideo(httptest.NewRequest("GET", "/videos/42/stream?Static=true&api_key=client", nil).WithContext(ctx2), "42")
		cancel2()
		env.openlistBlock.Store(false)
		logs.Reset()
		dec2.log("42")
		if dec2.stage != "openlist" || dec2.reason != "timeout" || !strings.Contains(logs.String(), "[openlist] resolve_failed item=42 reason=timeout") {
			t.Fatalf("openlist timeout: %+v log=%s", dec2, logs.String())
		}

		closed := httptest.NewServer(http.NotFoundHandler())
		closed.Close()
		down := newGateway(config{emby: closed.URL, key: "client", openlist: closed.URL})
		logs.Reset()
		down.resolveVideo(httptest.NewRequest("GET", "/videos/42/stream?Static=true&api_key=client", nil), "42").log("42")
		down.resolveOpenList(httptest.NewRequest("GET", "/", nil), "/secret").log("42")
		if !strings.Contains(logs.String(), "reason=transport") || strings.Contains(logs.String(), "secret") {
			t.Fatalf("transport log: %s", logs.String())
		}
	})
}

func TestWebSocketAndStreaming(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/events" {
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, "data: first\n\n")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		}
		if r.Header.Get("Upgrade") != "websocket" {
			http.Error(w, "upgrade required", http.StatusBadRequest)
			return
		}
		sum := sha1.Sum([]byte(r.Header.Get("Sec-WebSocket-Key") + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
		conn, rw, e := w.(http.Hijacker).Hijack()
		if e != nil {
			return
		}
		defer conn.Close()
		fmt.Fprintf(rw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", base64.StdEncoding.EncodeToString(sum[:]))
		rw.Flush()
		frame := make([]byte, 4)
		if _, e = io.ReadFull(rw, frame); e == nil {
			rw.Write(frame)
			rw.Flush()
		}
	}))
	defer backend.Close()
	front := httptest.NewServer(newGateway(config{backend.URL, "client", backend.URL, "token", 18096}))
	defer front.Close()
	u, _ := url.Parse(front.URL)
	conn, e := net.DialTimeout("tcp", u.Host, time.Second)
	if e != nil {
		t.Fatal(e)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(3 * time.Second))
	fmt.Fprintf(conn, "GET /embywebsocket HTTP/1.1\r\nHost: %s\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n\r\n", u.Host)
	reader := bufio.NewReader(conn)
	req, _ := http.NewRequest("GET", front.URL, nil)
	res, e := http.ReadResponse(reader, req)
	if e != nil || res.StatusCode != http.StatusSwitchingProtocols {
		t.Fatal("websocket handshake", e)
	}
	frame := []byte{0x81, 2, 'o', 'k'}
	conn.Write(frame)
	got := make([]byte, 4)
	if _, e = io.ReadFull(reader, got); e != nil || !bytes.Equal(got, frame) {
		t.Fatal("bidirectional upgrade", e)
	}
	conn.Close()

	client := &http.Client{Timeout: 3 * time.Second}
	res, e = client.Get(front.URL + "/events")
	if e != nil {
		t.Fatal(e)
	}
	defer res.Body.Close()
	if line, e := bufio.NewReader(res.Body).ReadString('\n'); e != nil || line != "data: first\n" {
		t.Fatal("stream flush", e)
	}
}

func TestRunServer(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	defer listener.Close()
	if err := runServer(context.Background(), &http.Server{Addr: address}); err == nil {
		t.Fatal("occupied address must report listen error")
	}
	listener.Close()

	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	listening := make(chan string, 1)
	server := &http.Server{
		Addr: "127.0.0.1:0",
		BaseContext: func(l net.Listener) context.Context {
			listening <- l.Addr().String()
			return context.Background()
		},
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(started)
			<-release
			fmt.Fprint(w, "completed")
		}),
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- runServer(ctx, server) }()
	select {
	case address = <-listening:
	case <-time.After(5 * time.Second):
		t.Fatal("listener did not start")
	}
	result := make(chan error, 1)
	go func() {
		client := &http.Client{Timeout: 5 * time.Second}
		deadline := time.Now().Add(5 * time.Second)
		for {
			res, err := client.Get("http://" + address)
			if err != nil {
				if time.Now().Before(deadline) {
					time.Sleep(10 * time.Millisecond)
					continue
				}
				result <- err
				return
			}
			body, err := io.ReadAll(res.Body)
			res.Body.Close()
			if err == nil && string(body) != "completed" {
				err = fmt.Errorf("unexpected response: %q", body)
			}
			result <- err
			return
		}
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("server did not start")
	}
	cancel()
	select {
	case err := <-done:
		t.Fatalf("shutdown abandoned active request: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	unblock()
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown did not finish")
	}
}

type benchTransport struct {
	body []byte
}

func (t benchTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	h := make(http.Header)
	if len(t.body) > 0 {
		h.Set("Content-Type", "application/json")
	}
	return &http.Response{
		StatusCode:    http.StatusOK,
		Header:        h,
		Body:          io.NopCloser(bytes.NewReader(t.body)),
		ContentLength: int64(len(t.body)),
		Request:       req,
	}, nil
}

type discardWriter struct {
	header http.Header
}

func (w *discardWriter) Header() http.Header         { return w.header }
func (w *discardWriter) Write(p []byte) (int, error) { return len(p), nil }
func (w *discardWriter) WriteHeader(int)             {}

func BenchmarkPassthrough(b *testing.B) {
	g := newGateway(config{"http://emby:8096", "key", "http://openlist:5244", "token", 18096})
	g.proxy.Transport = benchTransport{}
	req := httptest.NewRequest("GET", "http://gateway/Items/123/Images/Primary?tag=abc", nil)
	w := &discardWriter{header: make(http.Header)}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		clear(w.header)
		g.ServeHTTP(w, req)
	}
}

func BenchmarkPlaybackInfo(b *testing.B) {
	prev := log.Writer()
	log.SetOutput(io.Discard)
	defer log.SetOutput(prev)

	payload := []byte(`{"PlaySessionId":"sess-1","Extra":9007199254740993,"MediaSources":[{"Id":"remote","Path":"http://openlist:5244/d/115/movie.mkv","IsRemote":true,"TranscodingUrl":"old","MediaStreams":[{"Type":"Video"},{"Type":"Audio"}]},{"Id":"local","Path":"/mnt/a.mkv","IsRemote":false,"SupportsTranscoding":true},{"Id":"other","Path":"https://other.example/d/a.mkv","IsRemote":true,"SupportsTranscoding":true},{"Id":"live","Path":"http://openlist:5244/d/live.m3u8","IsRemote":true,"IsInfiniteStream":true}]}`)
	g := newGateway(config{"http://emby:8096", "key", "http://openlist:5244", "token", 18096})
	g.proxy.Transport = benchTransport{body: payload}
	reqBody := []byte(`{"UserId":"user-1"}`)
	w := &discardWriter{header: make(http.Header)}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		clear(w.header)
		req := httptest.NewRequest("POST", "http://gateway/emby/Items/42/PlaybackInfo?UserId=user", bytes.NewReader(reqBody))
		req.Header.Set("X-Emby-Token", "caller")
		g.ServeHTTP(w, req)
	}
}

func BenchmarkClassifyRoute(b *testing.B) {
	req := httptest.NewRequest("GET", "http://gateway/Items/123/Images/Primary?tag=abc", nil)
	b.ReportAllocs()
	b.ResetTimer()
	var kind routeKind
	var id string
	for i := 0; i < b.N; i++ {
		kind, id = classifyRoute(req)
	}
	_, _ = kind, id
}
