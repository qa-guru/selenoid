package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/qa-guru/selenoid/config"
	harpkg "github.com/qa-guru/selenoid/har"
	"github.com/qa-guru/selenoid/info"

	"github.com/imdario/mergo"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/client"
	"github.com/qa-guru/selenoid/event"
	"github.com/qa-guru/selenoid/jsonerror"
	"github.com/qa-guru/selenoid/service"
	"github.com/qa-guru/selenoid/session"
	"golang.org/x/net/websocket"
)

const slash = "/"

var (
	httpClient = &http.Client{
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	num     uint64
	numLock sync.RWMutex
)

type request struct {
	*http.Request
}

type sess struct {
	addr string
	id   string
}

// TODO There is simpler way to do this
func (r request) localaddr() string {
	addr := r.Context().Value(http.LocalAddrContextKey).(net.Addr).String()
	_, port, _ := net.SplitHostPort(addr)
	return net.JoinHostPort("127.0.0.1", port)
}

func (r request) session(id string) *sess {
	return &sess{r.localaddr(), id}
}

func (s *sess) url() string {
	return fmt.Sprintf("http://%s/wd/hub/session/%s", s.addr, s.id)
}

func (s *sess) Delete(requestId uint64) {
	log.Printf("[%d] [SESSION_TIMED_OUT] [%s]", requestId, s.id)
	r, err := http.NewRequest(http.MethodDelete, s.url(), nil)
	if err != nil {
		log.Printf("[%d] [DELETE_FAILED] [%s] [%v]", requestId, s.id, err)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), sessionDeleteTimeout)
	defer cancel()
	resp, err := httpClient.Do(r.WithContext(ctx))
	if resp != nil {
		defer resp.Body.Close()
	}
	if err == nil && resp.StatusCode == http.StatusOK {
		return
	}
	if err != nil {
		log.Printf("[%d] [DELETE_FAILED] [%s] [%v]", requestId, s.id, err)
	} else {
		log.Printf("[%d] [DELETE_FAILED] [%s] [%s]", requestId, s.id, resp.Status)
	}
}

func serial() uint64 {
	numLock.Lock()
	defer numLock.Unlock()
	id := num
	num++
	return id
}

func getSerial() uint64 {
	numLock.RLock()
	defer numLock.RUnlock()
	return num
}

func create(w http.ResponseWriter, r *http.Request) {
	sessionStartTime := time.Now()
	requestId := serial()
	user, remote := info.RequestInfo(r)
	body, err := io.ReadAll(r.Body)
	_ = r.Body.Close()
	if err != nil {
		log.Printf("[%d] [ERROR_READING_REQUEST] [%v]", requestId, err)
		jsonerror.InvalidArgument(err).Encode(w)
		queue.Drop()
		return
	}
	var browser struct {
		Caps    session.Caps `json:"desiredCapabilities"`
		W3CCaps struct {
			Caps       session.Caps    `json:"alwaysMatch"`
			FirstMatch []*session.Caps `json:"firstMatch"`
		} `json:"capabilities"`
	}
	err = json.Unmarshal(body, &browser)
	if err != nil {
		log.Printf("[%d] [BAD_JSON_FORMAT] [%v]", requestId, err)
		jsonerror.InvalidArgument(err).Encode(w)
		queue.Drop()
		return
	}
	if browser.W3CCaps.Caps.BrowserName() != "" && browser.Caps.BrowserName() == "" {
		browser.Caps = browser.W3CCaps.Caps
	}
	firstMatchCaps := browser.W3CCaps.FirstMatch
	if len(firstMatchCaps) == 0 {
		firstMatchCaps = append(firstMatchCaps, &session.Caps{})
	}
	var caps session.Caps
	var starter service.Starter
	var ok bool
	var sessionTimeout time.Duration
	var finalVideoName, finalLogName, finalHarName string
	for _, fmc := range firstMatchCaps {
		caps = browser.Caps
		_ = mergo.Merge(&caps, *fmc)
		caps.ProcessExtensionCapabilities()
		if err := validatePoolSelector(&caps); err != nil {
			log.Printf("[%d] [BAD_POOL_SELECTOR] [%s]", requestId, caps.RequestedPool())
			jsonerror.InvalidArgument(err).Encode(w)
			queue.Drop()
			return
		}
		sessionTimeout, err = getSessionTimeout(caps.SessionTimeout, maxTimeout, timeout)
		if err != nil {
			log.Printf("[%d] [BAD_SESSION_TIMEOUT] [%s]", requestId, caps.SessionTimeout)
			jsonerror.InvalidArgument(err).Encode(w)
			queue.Drop()
			return
		}
		resolution, err := getScreenResolution(caps.ScreenResolution)
		if err != nil {
			log.Printf("[%d] [BAD_SCREEN_RESOLUTION] [%s]", requestId, caps.ScreenResolution)
			jsonerror.InvalidArgument(err).Encode(w)
			queue.Drop()
			return
		}
		caps.ScreenResolution = resolution
		videoScreenSize, err := getVideoScreenSize(caps.VideoScreenSize, resolution)
		if err != nil {
			log.Printf("[%d] [BAD_VIDEO_SCREEN_SIZE] [%s]", requestId, caps.VideoScreenSize)
			jsonerror.InvalidArgument(err).Encode(w)
			queue.Drop()
			return
		}
		caps.VideoScreenSize = videoScreenSize
		finalVideoName = caps.VideoName
		if caps.Video && !disableDocker {
			caps.VideoName = getTemporaryFileName(videoOutputDir, videoFileExtension)
		}
		finalLogName = caps.LogName
		if logOutputDir != "" && (saveAllLogs || caps.Log) {
			caps.LogName = getTemporaryFileName(logOutputDir, logFileExtension)
		}
		// HAR is captured in-hub over CDP and written on session close, so no
		// temporary file / rename dance is needed — only the final name matters.
		finalHarName = caps.HARName
		starter, ok = manager.Find(caps, requestId)
		if ok {
			break
		}
	}
	if !ok {
		log.Printf("[%d] [ENVIRONMENT_NOT_AVAILABLE] [%s] [%s]", requestId, caps.BrowserName(), caps.Version)
		jsonerror.InvalidArgument(errors.New("Requested environment is not available")).Encode(w)
		queue.Drop()
		return
	}
	if err := caps.MinImageCapabilityError(); err != nil {
		log.Printf("[%d] [MIN_IMAGE_CAPS] [%s] [%s] [%v]", requestId, caps.BrowserName(), caps.Version, err)
		jsonerror.InvalidArgument(err).Encode(w)
		queue.Drop()
		return
	}
	startedService, err := starter.StartWithCancel()
	if err != nil {
		log.Printf("[%d] [SERVICE_STARTUP_FAILED] [%v]", requestId, err)
		jsonerror.SessionNotCreated(err).Encode(w)
		queue.Drop()
		return
	}
	u := startedService.Url
	cancel := startedService.Cancel
	host := "localhost"
	if startedService.Origin != "" {
		host = startedService.Origin
	}
	// Pool routing metadata echoed into value.capabilities so the client sees
	// which pool actually served the session (and why, when rerouted).
	servedPool := startedService.ServedPool
	if servedPool == "" {
		servedPool = "cold"
	}
	requestedPool := caps.RequestedPool()
	if requestedPool == "" {
		requestedPool = "cold"
	}
	poolMeta := map[string]interface{}{
		"servedPool":    servedPool,
		"requestedPool": requestedPool,
	}
	if startedService.ServedSlot != "" {
		poolMeta["servedSlot"] = startedService.ServedSlot
	}
	if startedService.PoolNote != "" {
		poolMeta["forcedPoolReason"] = startedService.PoolNote
	}

	var resp *http.Response
	maxSessionAttempts := retryCount
	sessionAttemptTimeout := newSessionAttemptTimeout
	i := 1
	for ; ; i++ {
		r.URL.Host, r.URL.Path = u.Host, path.Join(u.Path, r.URL.Path)
		newBody := rewriteCatalogBrowserVersionForDriver(normalizeWebDriverBrowserNames(removeSelenoidOptions(body)))
		req, _ := http.NewRequest(http.MethodPost, r.URL.String(), bytes.NewReader(newBody))
		contentType := r.Header.Get("Content-Type")
		if len(contentType) > 0 {
			req.Header.Set("Content-Type", contentType)
		}
		req.Host = host
		ctx, cancelAttempt := context.WithTimeout(r.Context(), sessionAttemptTimeout)
		log.Printf("[%d] [SESSION_ATTEMPTED] [%s] [%d]", requestId, u.String(), i)
		rsp, err := httpClient.Do(req.WithContext(ctx))
		if ctx.Err() != nil {
			cancelAttempt()
			if rsp != nil {
				_ = rsp.Body.Close()
			}
			switch ctx.Err() {
			case context.DeadlineExceeded:
				log.Printf("[%d] [SESSION_ATTEMPT_TIMED_OUT] [%s]", requestId, sessionAttemptTimeout)
				if i < maxSessionAttempts {
					continue
				}
				err := fmt.Errorf("New session attempts retry count exceeded")
				log.Printf("[%d] [SESSION_FAILED] [%s] [%s]", requestId, u.String(), err)
				jsonerror.UnknownError(err).Encode(w)
			case context.Canceled:
				log.Printf("[%d] [CLIENT_DISCONNECTED] [%s] [%s] [%.2fs]", requestId, user, remote, info.SecondsSince(sessionStartTime))
			}
			queue.Drop()
			cancel()
			return
		}
		cancelAttempt()
		if err != nil {
			if rsp != nil {
				_ = rsp.Body.Close()
			}
			log.Printf("[%d] [SESSION_FAILED] [%s] [%s]", requestId, u.String(), err)
			jsonerror.SessionNotCreated(err).Encode(w)
			queue.Drop()
			cancel()
			return
		}
		if rsp.StatusCode == http.StatusNotFound && u.Path == "" {
			u.Path = "/wd/hub"
			continue
		}
		resp = rsp
		break
	}
	defer resp.Body.Close()
	var s struct {
		Value struct {
			ID string `json:"sessionId"`
		}
		ID string `json:"sessionId"`
	}
	location := resp.Header.Get("Location")
	if location != "" {
		l, err := url.Parse(location)
		if err == nil {
			fragments := strings.Split(l.Path, slash)
			s.ID = fragments[len(fragments)-1]
			u := &url.URL{
				Scheme: "http",
				Host:   hostname,
				Path:   path.Join("/wd/hub/session", s.ID),
			}
			w.Header().Add("Location", u.String())
			w.WriteHeader(resp.StatusCode)
		}
	} else {
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			log.Printf("[%d] [ERROR_READING_RESPONSE] [%v]", requestId, err)
			queue.Drop()
			cancel()
			w.WriteHeader(resp.StatusCode)
			return
		}
		newBody, sessionId, err := processBody(body, r.Host, poolMeta)
		if err != nil {
			log.Printf("[%d] [ERROR_PROCESSING_RESPONSE] [%v]", requestId, err)
			queue.Drop()
			cancel()
			w.WriteHeader(resp.StatusCode)
			return
		}
		resp.Body = io.NopCloser(bytes.NewReader(newBody))
		resp.ContentLength = int64(len(newBody))
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(newBody)
		s.ID = sessionId
	}
	if s.ID == "" {
		log.Printf("[%d] [SESSION_FAILED] [%s] [%s]", requestId, u.String(), resp.Status)
		queue.Drop()
		cancel()
		return
	}
	sess := &session.Session{
		Quota:      user,
		Caps:       caps,
		URL:        u,
		Container:  startedService.Container,
		HostPort:   startedService.HostPort,
		Origin:     startedService.Origin,
		ServedPool: servedPool,
		ServedSlot: startedService.ServedSlot,
		Timeout:    sessionTimeout,
		TimeoutCh: onTimeout(sessionTimeout, func() {
			request{r}.session(s.ID).Delete(requestId)
		}),
		Started: time.Now()}
	var harRecorder *harpkg.Session
	if harCaptureEnabled(caps, devtoolsWsHostPort(startedService.HostPort.Devtools)) {
		harRecorder = startHarCapture(requestId, preprocessSessionId(s.ID), devtoolsWsHostPort(startedService.HostPort.Devtools), caps.HARBodies())
	}
	cancelAndRenameFiles := func() {
		cancel()
		sessionId := preprocessSessionId(s.ID)
		e := event.Event{
			RequestId: requestId,
			SessionId: sessionId,
			Session:   sess,
		}
		if caps.Video && !disableDocker {
			oldVideoName := filepath.Join(videoOutputDir, caps.VideoName)
			if finalVideoName == "" {
				finalVideoName = sessionId + videoFileExtension
				e.Session.Caps.VideoName = finalVideoName
			}
			newVideoName := filepath.Join(videoOutputDir, finalVideoName)
			if err := waitForVideoArtifact(oldVideoName, 15*time.Second); err != nil {
				log.Printf("[%d] [VIDEO_ERROR] [%s]", requestId, fmt.Sprintf("Video artifact not ready at %s: %v", oldVideoName, err))
			} else if err := os.Rename(oldVideoName, newVideoName); err != nil {
				log.Printf("[%d] [VIDEO_ERROR] [%s]", requestId, fmt.Sprintf("Failed to rename %s to %s: %v", oldVideoName, newVideoName, err))
			} else {
				createdFile := event.CreatedFile{
					Event: e,
					Name:  newVideoName,
					Type:  "video",
				}
				event.FileCreated(createdFile)
			}
		}
		if logOutputDir != "" && (saveAllLogs || caps.Log) {
			//The following logic will fail if -capture-driver-logs is enabled and a session is requested in driver mode.
			//Specifying both -log-output-dir and -capture-driver-logs in that case is considered a misconfiguration.
			oldLogName := filepath.Join(logOutputDir, caps.LogName)
			if finalLogName == "" {
				finalLogName = sessionId + logFileExtension
				e.Session.Caps.LogName = finalLogName
			}
			newLogName := filepath.Join(logOutputDir, finalLogName)
			err := os.Rename(oldLogName, newLogName)
			if err != nil {
				log.Printf("[%d] [LOG_ERROR] [%s]", requestId, fmt.Sprintf("Failed to rename %s to %s: %v", oldLogName, newLogName, err))
			} else {
				createdFile := event.CreatedFile{
					Event: e,
					Name:  newLogName,
					Type:  "log",
				}
				event.FileCreated(createdFile)
			}
		}
		if harRecorder != nil {
			rec := harRecorder.Stop()
			if finalHarName == "" {
				finalHarName = sessionId + harFileExtension
				e.Session.Caps.HARName = finalHarName
			}
			harPath := filepath.Join(harOutputDir, finalHarName)
			if err := rec.WriteFile(harPath, caps.TestName); err != nil {
				log.Printf("[%d] [HAR_ERROR] [%s]", requestId, fmt.Sprintf("Failed to write HAR %s: %v", harPath, err))
			} else {
				createdFile := event.CreatedFile{
					Event: e,
					Name:  harPath,
					Type:  "har",
				}
				event.FileCreated(createdFile)
				log.Printf("[%d] [HAR_SAVED] [%s] [%s] [%d entries]", requestId, sessionId, finalHarName, rec.EntryCount())
			}
		}
		event.SessionStopped(event.StoppedSession{Event: e})
	}
	sess.Cancel = cancelAndRenameFiles
	sessions.Put(s.ID, sess)
	poolRoutes.record(s.ID, caps.RequestedPool(), servedPool, startedService.ServedSlot, startedService.PoolNote)
	queue.Create()
	log.Printf("[%d] [SESSION_CREATED] [%s] [%d] [%.2fs]", requestId, s.ID, i, info.SecondsSince(sessionStartTime))
}

// validatePoolSelector rejects unsupported pool selector values before routing.
// The selector is binary: unset/cold is the default, warm is the explicit
// opt-in — there is no "auto" third state. "hot" is deliberately refused:
// hot slots live behind POST /pool/lease on the orchestrator and are not
// attachable through the hub /session flow.
func validatePoolSelector(caps *session.Caps) error {
	switch caps.RequestedPool() {
	case "", "cold", "warm":
		return nil
	case "hot":
		return errors.New("pool=hot is not routable through /session — lease hot slots via POST /pool/lease on the pool orchestrator")
	default:
		return fmt.Errorf("unknown pool selector %q (valid: cold, warm)", caps.RequestedPool())
	}
}

func removeSelenoidOptions(input []byte) []byte {
	body := make(map[string]interface{})
	_ = json.Unmarshal(input, &body)
	const selenoidOptions = "selenoid:options"
	// "pool" is hub routing metadata — strip it so strict drivers do not see an
	// unknown non-prefixed capability.
	const poolSelector = "pool"
	if raw, ok := body["desiredCapabilities"]; ok {
		if dc, ok := raw.(map[string]interface{}); ok {
			delete(dc, selenoidOptions)
			delete(dc, poolSelector)
		}
	}
	if raw, ok := body["capabilities"]; ok {
		if c, ok := raw.(map[string]interface{}); ok {
			if raw, ok := c["alwaysMatch"]; ok {
				if am, ok := raw.(map[string]interface{}); ok {
					delete(am, selenoidOptions)
					delete(am, poolSelector)
				}
			}
			if raw, ok := c["firstMatch"]; ok {
				if fm, ok := raw.([]interface{}); ok {
					for _, raw := range fm {
						if c, ok := raw.(map[string]interface{}); ok {
							delete(c, selenoidOptions)
							delete(c, poolSelector)
						}
					}
				}
			}
		}
	}
	ret, _ := json.Marshal(body)
	return ret
}

// rewriteCatalogBrowserVersionForDriver strips Selenoid catalog suffixes (e.g. "-min")
// from W3C browserVersion / JSONWP version before proxying to the browser driver.
// Catalog keys like "151.0-min" select qaguru/webdriver-*:*-min images, but drivers
// (especially geckodriver) match browserVersion against the real browser version
// and reject suffixes that are not part of the browser build.
func rewriteCatalogBrowserVersionForDriver(input []byte) []byte {
	body := make(map[string]interface{})
	if err := json.Unmarshal(input, &body); err != nil {
		return input
	}
	changed := false
	if raw, ok := body["desiredCapabilities"]; ok {
		if dc, ok := raw.(map[string]interface{}); ok {
			if rewriteBrowserVersionFields(dc) {
				changed = true
			}
		}
	}
	if raw, ok := body["capabilities"]; ok {
		if c, ok := raw.(map[string]interface{}); ok {
			if raw, ok := c["alwaysMatch"]; ok {
				if am, ok := raw.(map[string]interface{}); ok {
					if rewriteBrowserVersionFields(am) {
						changed = true
					}
				}
			}
			if raw, ok := c["firstMatch"]; ok {
				if fm, ok := raw.([]interface{}); ok {
					for _, raw := range fm {
						if caps, ok := raw.(map[string]interface{}); ok {
							if rewriteBrowserVersionFields(caps) {
								changed = true
							}
						}
					}
				}
			}
		}
	}
	if !changed {
		return input
	}
	ret, err := json.Marshal(body)
	if err != nil {
		return input
	}
	return ret
}

func rewriteBrowserVersionFields(caps map[string]interface{}) bool {
	changed := false
	for _, key := range []string{"browserVersion", "version"} {
		raw, ok := caps[key]
		if !ok {
			continue
		}
		v, ok := raw.(string)
		if !ok || v == "" {
			continue
		}
		rewritten := catalogVersionForDriver(v)
		if rewritten != v {
			caps[key] = rewritten
			changed = true
		}
	}
	return changed
}

func catalogVersionForDriver(version string) string {
	const minSuffix = "-min"
	if strings.HasSuffix(version, minSuffix) {
		return strings.TrimSuffix(version, minSuffix)
	}
	return version
}

func normalizeWebDriverBrowserNames(input []byte) []byte {
	body := make(map[string]interface{})
	if err := json.Unmarshal(input, &body); err != nil {
		return input
	}
	if raw, ok := body["desiredCapabilities"]; ok {
		if dc, ok := raw.(map[string]interface{}); ok {
			config.NormalizeWebDriverBrowserNameInCaps(dc)
		}
	}
	if raw, ok := body["capabilities"]; ok {
		if c, ok := raw.(map[string]interface{}); ok {
			if raw, ok := c["alwaysMatch"]; ok {
				if am, ok := raw.(map[string]interface{}); ok {
					config.NormalizeWebDriverBrowserNameInCaps(am)
				}
			}
			if raw, ok := c["firstMatch"]; ok {
				if fm, ok := raw.([]interface{}); ok {
					for _, raw := range fm {
						if c, ok := raw.(map[string]interface{}); ok {
							config.NormalizeWebDriverBrowserNameInCaps(c)
						}
					}
				}
			}
		}
	}
	ret, err := json.Marshal(body)
	if err != nil {
		return input
	}
	return ret
}

func processBody(input []byte, host string, extra map[string]interface{}) ([]byte, string, error) {
	body := make(map[string]interface{})
	sessionId := ""
	err := json.Unmarshal(input, &body)
	if err != nil {
		return nil, sessionId, fmt.Errorf("parse body response: %v", err)
	}
	// handle jsonwp response from older browsers (chrome < 75)
	if rawId, ok := body["sessionId"]; ok {
		if si, ok := rawId.(string); ok {
			sessionId = si
		}
	} else {
		if raw, ok := body["value"]; ok {
			if v, ok := raw.(map[string]interface{}); ok {
				if raw, ok := v["capabilities"]; ok {
					if c, ok := raw.(map[string]interface{}); ok {
						sessionId = v["sessionId"].(string)
						c["se:cdp"] = fmt.Sprintf("ws://%s/devtools/%s/", host, sessionId)
						if rbv, ok := c["browserVersion"]; ok {
							if bv, ok := rbv.(string); ok {
								c["se:cdpVersion"] = bv
							}
						}
						for k, val := range extra {
							c[k] = val
						}
					}
				}
			}
		}
	}
	ret, err := json.Marshal(body)
	if err != nil {
		return nil, sessionId, fmt.Errorf("marshal response: %v", err)
	}
	return ret, sessionId, nil
}

func preprocessSessionId(sid string) string {
	if ggrHost != nil {
		return ggrHost.Sum() + sid
	}
	return sid
}

func waitForVideoArtifact(path string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		fi, err := os.Stat(path)
		if err == nil && fi.Size() > 0 {
			return nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	fi, err := os.Stat(path)
	if err != nil {
		return err
	}
	if fi.Size() == 0 {
		return fmt.Errorf("video file is empty")
	}
	return nil
}

const (
	videoFileExtension = ".mp4"
	logFileExtension   = ".log"
)

var (
	fullFormat  = regexp.MustCompile(`^([0-9]+x[0-9]+)x(8|16|24)$`)
	shortFormat = regexp.MustCompile(`^[0-9]+x[0-9]+$`)
)

func getScreenResolution(input string) (string, error) {
	if input == "" {
		return "1920x1080x24", nil
	}
	if fullFormat.MatchString(input) {
		return input, nil
	}
	if shortFormat.MatchString(input) {
		return fmt.Sprintf("%sx24", input), nil
	}
	return "", fmt.Errorf(
		"malformed screenResolution capability: %s, correct format is WxH (1920x1080) or WxHxD (1920x1080x24)",
		input,
	)
}

func shortenScreenResolution(screenResolution string) string {
	return fullFormat.FindStringSubmatch(screenResolution)[1]
}

func screenSizePixels(input string) (width, height int) {
	res, err := getScreenResolution(input)
	if err != nil {
		res = "1920x1080x24"
	}
	short := shortenScreenResolution(res)
	if _, scanErr := fmt.Sscanf(short, "%dx%d", &width, &height); scanErr != nil || width <= 0 || height <= 0 {
		return 1920, 1080
	}
	return width, height
}

func getVideoScreenSize(videoScreenSize string, screenResolution string) (string, error) {
	if videoScreenSize != "" {
		if shortFormat.MatchString(videoScreenSize) {
			return videoScreenSize, nil
		}
		return "", fmt.Errorf(
			"malformed videoScreenSize capability: %s, correct format is WxH (1920x1080)",
			videoScreenSize,
		)
	}
	return shortenScreenResolution(screenResolution), nil
}

func getSessionTimeout(sessionTimeout string, maxTimeout time.Duration, defaultTimeout time.Duration) (time.Duration, error) {
	if sessionTimeout != "" {
		st, err := time.ParseDuration(sessionTimeout)
		if err != nil {
			return 0, fmt.Errorf("invalid sessionTimeout capability: %v", err)
		}
		if st <= maxTimeout {
			return st, nil
		}
		return maxTimeout, nil
	}
	return defaultTimeout, nil
}

func getTemporaryFileName(dir string, extension string) string {
	filename := ""
	for {
		filename = generateRandomFileName(extension)
		_, err := os.Stat(filepath.Join(dir, filename))
		if err != nil {
			break
		}
	}
	return filename
}

func generateRandomFileName(extension string) string {
	randBytes := make([]byte, 16)
	_, _ = rand.Read(randBytes)
	return "selenoid" + hex.EncodeToString(randBytes) + extension
}

const vendorPrefix = "aerokube"

func proxy(w http.ResponseWriter, r *http.Request) {
	done := make(chan func())
	go func() {
		(<-done)()
	}()
	cancel := func() {}
	defer func() {
		done <- cancel
	}()
	requestId := serial()
	fragments := strings.Split(r.URL.Path, slash)
	if r.Method == http.MethodDelete && len(fragments) == 3 {
		id := fragments[2]
		if sess, ok := sessions.Get(id); ok && isPlaywrightSession(sess) {
			playwrightDeleteSession(requestId, id, "", "")
			w.WriteHeader(http.StatusOK)
			return
		}
	}
	(&httputil.ReverseProxy{
		Director: func(r *http.Request) {
			fragments := strings.Split(r.URL.Path, slash)
			id := fragments[2]
			sess, ok := sessions.Get(id)
			if ok {
				if len(fragments) >= 4 && fragments[3] == vendorPrefix {
					newFragments := []string{"", fragments[4], id}
					if len(fragments) >= 5 {
						newFragments = append(newFragments, fragments[5:]...)
					}
					r.URL.Host = (&request{r}).localaddr()
					r.URL.Path = path.Clean(strings.Join(newFragments, slash))
					return
				}
				sess.Lock.Lock()
				defer sess.Lock.Unlock()
				select {
				case <-sess.TimeoutCh:
				default:
					close(sess.TimeoutCh)
				}
				if r.Method == http.MethodDelete && len(fragments) == 3 {
					if enableFileUpload {
						_ = os.RemoveAll(filepath.Join(os.TempDir(), id))
					}
					cancel = sess.Cancel
					sessions.Remove(id)
					queue.Release()
					log.Printf("[%d] [SESSION_DELETED] [%s]", requestId, id)
				} else {
					sess.TimeoutCh = onTimeout(sess.Timeout, func() {
						request{r}.session(id).Delete(requestId)
					})
					if len(fragments) == 4 && fragments[len(fragments)-1] == "file" && enableFileUpload {
						r.Header.Set("X-Selenoid-File", filepath.Join(os.TempDir(), id))
						r.URL.Path = "/file"
						return
					}
				}
				seUploadPath, uploadPath := "/se/file", "/file"
				if strings.HasSuffix(r.URL.Path, seUploadPath) {
					r.URL.Path = strings.TrimSuffix(r.URL.Path, seUploadPath) + uploadPath
				}
				r.URL.Host, r.URL.Path = sess.URL.Host, path.Clean(sess.URL.Path+r.URL.Path)
				r.Host = "localhost"
				if sess.Origin != "" {
					r.Host = sess.Origin
				}
				return
			}
			r.URL.Path = paths.Error
		},
		ErrorHandler: defaultErrorHandler(requestId),
	}).ServeHTTP(w, r)
}

func defaultErrorHandler(requestId uint64) func(http.ResponseWriter, *http.Request, error) {
	return func(w http.ResponseWriter, r *http.Request, err error) {
		user, remote := info.RequestInfo(r)
		log.Printf("[%d] [CLIENT_DISCONNECTED] [%s] [%s] [Error: %v]", requestId, user, remote, err)
		w.WriteHeader(http.StatusBadGateway)
	}
}

func reverseProxy(hostFn func(sess *session.Session) string, status string) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		requestId := serial()
		sid, remainingPath := splitRequestPath(r.URL.Path)
		sess, ok := sessions.Get(sid)
		if ok {
			select {
			case <-sess.TimeoutCh:
			default:
				close(sess.TimeoutCh)
			}
			sess.TimeoutCh = onTimeout(sess.Timeout, func() {
				request{r}.session(sid).Delete(requestId)
			})
			(&httputil.ReverseProxy{
				Director: func(r *http.Request) {
					r.URL.Scheme = "http"
					r.URL.Host = hostFn(sess)
					r.URL.Path = remainingPath
					log.Printf("[%d] [%s] [%s] [%s]", requestId, status, sid, remainingPath)
				},
				ErrorHandler: defaultErrorHandler(requestId),
			}).ServeHTTP(w, r)
		} else {
			jsonerror.InvalidSessionID(fmt.Errorf("unknown session %s", sid)).Encode(w)
			log.Printf("[%d] [SESSION_NOT_FOUND] [%s]", requestId, sid)
		}
	}
}

func splitRequestPath(p string) (string, string) {
	fragments := strings.Split(p, slash)
	return fragments[2], slash + strings.Join(fragments[3:], slash)
}

// devtools proxies a live session to its container devtools port. A
// websocket request on a missing session (or on a session without a
// devtools port) still completes the upgrade and is then closed cleanly —
// the same upgrade-first behavior as /vnc/ and /logs/. A 404 handshake
// failure is printed as a console error by every watching browser, and
// live viewers attaching to very short sessions inevitably land
// post-mortem.
func devtools(w http.ResponseWriter, r *http.Request) {
	sid, _ := splitRequestPath(r.URL.Path)
	sess, ok := sessions.Get(sid)
	if ok && sess.HostPort.Devtools != "" {
		reverseProxy(func(sess *session.Session) string { return sess.HostPort.Devtools }, "DEVTOOLS")(w, r)
		return
	}
	if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") &&
		strings.Contains(strings.ToLower(r.Header.Get("Connection")), "upgrade") {
		requestId := serial()
		if ok {
			log.Printf("[%d] [DEVTOOLS_NOT_ENABLED] [%s]", requestId, sid)
		} else {
			log.Printf("[%d] [SESSION_NOT_FOUND] [%s]", requestId, sid)
		}
		websocket.Handler(func(wsconn *websocket.Conn) { _ = wsconn.Close() }).ServeHTTP(w, r)
		return
	}
	reverseProxy(func(sess *session.Session) string { return sess.HostPort.Devtools }, "DEVTOOLS")(w, r)
}

func fileUpload(w http.ResponseWriter, r *http.Request) {
	var jsonRequest struct {
		File []byte `json:"file"`
	}
	err := json.NewDecoder(r.Body).Decode(&jsonRequest)
	if err != nil {
		jsonerror.InvalidArgument(err).Encode(w)
		return
	}
	z, err := zip.NewReader(bytes.NewReader(jsonRequest.File), int64(len(jsonRequest.File)))
	if err != nil {
		jsonerror.InvalidArgument(err).Encode(w)
		return
	}
	if len(z.File) != 1 {
		err := fmt.Errorf("expected there to be only 1 file. There were: %d", len(z.File))
		jsonerror.InvalidArgument(err).Encode(w)
		return
	}
	file := z.File[0]
	src, err := file.Open()
	if err != nil {
		jsonerror.InvalidArgument(err).Encode(w)
		return
	}
	defer src.Close()
	dir := r.Header.Get("X-Selenoid-File")
	err = os.MkdirAll(dir, 0755)
	if err != nil {
		jsonerror.UnknownError(err).Encode(w)
		return
	}
	fileName := filepath.Join(dir, file.Name)
	dst, err := os.OpenFile(fileName, os.O_WRONLY|os.O_CREATE, 0644)
	if err != nil {
		jsonerror.UnknownError(err).Encode(w)
		return
	}
	defer dst.Close()
	_, err = io.Copy(dst, src)
	if err != nil {
		jsonerror.UnknownError(err).Encode(w)
		return
	}

	reply := struct {
		V string `json:"value"`
	}{
		V: fileName,
	}
	_ = json.NewEncoder(w).Encode(reply)
}

func vnc(wsconn *websocket.Conn) {
	defer wsconn.Close()
	requestId := serial()
	sid, _ := splitRequestPath(wsconn.Request().URL.Path)
	sess, ok := sessions.Get(sid)
	if ok {
		vncHostPort := sess.HostPort.VNC
		if vncHostPort != "" {
			log.Printf("[%d] [VNC_ENABLED] [%s]", requestId, sid)
			var d net.Dialer
			conn, err := d.DialContext(wsconn.Request().Context(), "tcp", vncHostPort)
			if err != nil {
				log.Printf("[%d] [VNC_ERROR] [%v]", requestId, err)
				return
			}
			defer conn.Close()
			wsconn.PayloadType = websocket.BinaryFrame
			go func() {
				_, _ = io.Copy(wsconn, conn)
				_ = wsconn.Close()
				log.Printf("[%d] [VNC_SESSION_CLOSED] [%s]", requestId, sid)
			}()
			_, _ = io.Copy(conn, wsconn)
			log.Printf("[%d] [VNC_CLIENT_DISCONNECTED] [%s]", requestId, sid)
		} else {
			log.Printf("[%d] [VNC_NOT_ENABLED] [%s]", requestId, sid)
		}
	} else {
		log.Printf("[%d] [SESSION_NOT_FOUND] [%s]", requestId, sid)
	}
}

const (
	jsonParam             = "json"
	defaultVideoListLimit = 10
	maxVideoListLimit     = 100
)

type videoListResponse struct {
	Videos []string `json:"videos"`
	Total  int      `json:"total"`
	Limit  int      `json:"limit"`
	Offset int      `json:"offset"`
}

func logs(w http.ResponseWriter, r *http.Request) {
	requestId := serial()
	fileNameOrSessionID := strings.TrimPrefix(r.URL.Path, paths.Logs)
	if logOutputDir != "" && (fileNameOrSessionID == "" || strings.HasSuffix(fileNameOrSessionID, logFileExtension)) {
		if r.Method == http.MethodDelete {
			deleteFileIfExists(requestId, w, r, logOutputDir, paths.Logs, "DELETED_LOG_FILE")
			return
		}
		user, remote := info.RequestInfo(r)
		if _, ok := r.URL.Query()[jsonParam]; ok {
			listFilesAsJson(requestId, w, logOutputDir, "LOG_ERROR")
			return
		}
		log.Printf("[%d] [LOG_LISTING] [%s] [%s]", requestId, user, remote)
		fileServer := http.StripPrefix(paths.Logs, http.FileServer(http.Dir(logOutputDir)))
		fileServer.ServeHTTP(w, r)
		return
	}
	websocket.Handler(streamLogs).ServeHTTP(w, r)
}

func listFilesAsJson(requestId uint64, w http.ResponseWriter, dir string, errStatus string) {
	files, err := os.ReadDir(dir)
	if err != nil {
		log.Printf("[%d] [%s] [%s]", requestId, errStatus, fmt.Sprintf("Failed to list directory %s: %v", logOutputDir, err))
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	var ret []string
	for _, f := range files {
		ret = append(ret, f.Name())
	}
	w.Header().Add("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(ret)
}

func parseVideoListLimitOffset(query url.Values) (limit, offset int) {
	limit = defaultVideoListLimit
	if raw := query.Get("limit"); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil {
			limit = parsed
		}
	}
	if limit <= 0 {
		limit = defaultVideoListLimit
	}
	if limit > maxVideoListLimit {
		limit = maxVideoListLimit
	}

	if raw := query.Get("offset"); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil {
			offset = parsed
		}
	}
	if offset < 0 {
		offset = 0
	}
	return limit, offset
}

func filterFileNames(names []string, q string) []string {
	if q == "" {
		return names
	}
	filtered := make([]string, 0, len(names))
	for _, name := range names {
		if strings.Contains(name, q) {
			filtered = append(filtered, name)
		}
	}
	return filtered
}

func paginateFileNames(names []string, limit, offset int) []string {
	if offset >= len(names) {
		return []string{}
	}
	end := offset + limit
	if end > len(names) {
		end = len(names)
	}
	page := make([]string, end-offset)
	copy(page, names[offset:end])
	return page
}

func listVideosAsJson(requestId uint64, w http.ResponseWriter, r *http.Request, dir string) {
	files, err := os.ReadDir(dir)
	if err != nil {
		log.Printf("[%d] [VIDEO_ERROR] [%s]", requestId, fmt.Sprintf("Failed to list directory %s: %v", dir, err))
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	names := make([]string, 0, len(files))
	for _, f := range files {
		names = append(names, f.Name())
	}
	query := r.URL.Query()
	names = filterFileNames(names, query.Get("q"))
	limit, offset := parseVideoListLimitOffset(query)
	page := paginateFileNames(names, limit, offset)
	w.Header().Add("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(videoListResponse{
		Videos: page,
		Total:  len(names),
		Limit:  limit,
		Offset: offset,
	})
}

func streamLogs(wsconn *websocket.Conn) {
	defer wsconn.Close()
	requestId := serial()
	sid, _ := splitRequestPath(wsconn.Request().URL.Path)
	sess, ok := sessions.Get(sid)
	if ok && sess.Container != nil {
		log.Printf("[%d] [CONTAINER_LOGS] [%s]", requestId, sess.Container.ID)
		r, err := cli.ContainerLogs(wsconn.Request().Context(), sess.Container.ID, client.ContainerLogsOptions{
			ShowStdout: true,
			ShowStderr: true,
			Follow:     true,
		})
		if err != nil {
			log.Printf("[%d] [CONTAINER_LOGS_ERROR] [%v]", requestId, err)
			return
		}
		defer r.Close()
		wsconn.PayloadType = websocket.BinaryFrame
		_, _ = stdcopy.StdCopy(wsconn, wsconn, r)
		log.Printf("[%d] [CONTAINER_LOGS_DISCONNECTED] [%s]", requestId, sid)
	} else {
		log.Printf("[%d] [SESSION_NOT_FOUND] [%s]", requestId, sid)
	}
}

func status(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	ready := limit > sessions.Len()
	_ = json.NewEncoder(w).Encode(
		map[string]interface{}{
			"value": map[string]interface{}{
				"message": fmt.Sprintf("Selenoid %s built at %s", gitRevision, buildStamp),
				"ready":   ready,
			},
		})
}

func welcome(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(fmt.Sprintf("You are using Selenoid %s!", gitRevision)))
}

func onTimeout(t time.Duration, f func()) chan struct{} {
	cancel := make(chan struct{})
	go func(cancel chan struct{}) {
		select {
		case <-time.After(t):
			f()
		case <-cancel:
		}
	}(cancel)
	return cancel
}
