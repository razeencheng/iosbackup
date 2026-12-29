package app

import (
	"bytes"
	"encoding/json"
	"errors"
	"html/template"
	"io"
	"log"
	"net/http"
	"sort"
	"strings"
	"time"

	"iosbackup/internal/autoauth"
	"iosbackup/internal/buildinfo"
	"iosbackup/internal/i18n"
)

var forbiddenAutoAuthBundleKeys = map[string]struct{}{
	"passcode": {}, "pin": {}, "password": {},
	"share_a": {}, "share_a_b64": {},
	"ct": {}, "ciphertext": {}, "ciphertext_b64": {},
	"tag": {}, "tag_b64": {}, "nonce": {}, "nonce_b64": {}, "salt": {}, "salt_b64": {},
	"wifi_pass": {}, "wifi_psk": {}, "psk": {}, "ble_passkey": {}, "private_key": {},
}

type autoAuthDeviceView struct {
	UDID              string                  `json:"udid"`
	Name              string                  `json:"name"`
	Online            bool                    `json:"online"`
	DeviceIDHash      string                  `json:"device_id_hash"`
	Configured        bool                    `json:"configured"`
	Enabled           bool                    `json:"enabled"`
	Receiver          string                  `json:"receiver,omitempty"`
	Endpoint          string                  `json:"endpoint,omitempty"`
	TLSMode           string                  `json:"tls_mode,omitempty"`
	SPKISHA256        string                  `json:"spki_sha256,omitempty"`
	ReplayMode        string                  `json:"replay_mode,omitempty"`
	KeyID             string                  `json:"key_id,omitempty"`
	PasscodeMode      string                  `json:"passcode_mode,omitempty"`
	AllowInsecureHTTP bool                    `json:"allow_insecure_http,omitempty"`
	AllowedSources    []string                `json:"allowed_sources,omitempty"`
	PreUnlockDelaySec int                     `json:"pre_unlock_delay_sec"`
	FuseCount         int                     `json:"fuse_count"`
	FuseMax           int                     `json:"fuse_max"`
	FuseLocked        bool                    `json:"fuse_locked"`
	CooldownUntil     string                  `json:"cooldown_until,omitempty"`
	LastProbe         *autoAuthProbeTelemetry `json:"last_probe,omitempty"`
}

type autoAuthStateResponse struct {
	SecretStoreAvailable bool                 `json:"secret_store_available"`
	ConfigLoadFailed     bool                 `json:"config_load_failed,omitempty"`
	AllowCIDRs           []string             `json:"allow_cidrs"`
	Devices              []autoAuthDeviceView `json:"devices"`
}

type autoAuthPageData struct {
	Locale      string
	Timezone    string
	CSRFToken   string
	Version     string
	Commit      string
	SourceURL   string
	AuthEnabled bool
}

func (app *application) handleAutoAuthPage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, i18n.MethodNotAllowed)
		return
	}
	markup, err := templateFS.ReadFile("templates/auto_auth.html")
	if err != nil {
		log.Printf("event=ui.template_read_failed page=auto_auth error=%v", err)
		writeError(w, http.StatusInternalServerError, i18n.PageRenderFailed)
		return
	}
	parsed, err := template.New("auto_auth.html").Funcs(template.FuncMap{"t": uiText}).Parse(string(markup))
	if err != nil {
		log.Printf("event=ui.template_parse_failed page=auto_auth error=%v", err)
		writeError(w, http.StatusInternalServerError, i18n.PageRenderFailed)
		return
	}
	data := autoAuthPageData{
		Locale:      i18n.ResolveRequest(r),
		Timezone:    app.deploymentLocation().String(),
		CSRFToken:   app.csrfManager.Token(),
		Version:     buildinfo.Version,
		Commit:      buildinfo.Commit,
		SourceURL:   buildinfo.SourceURL,
		AuthEnabled: app.authManager.Enabled(),
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if err := parsed.Execute(w, data); err != nil {
		log.Printf("event=ui.render_failed page=auto_auth error=%v", err)
	}
}

func (app *application) handleAutoAuthState(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, i18n.MethodNotAllowed)
		return
	}
	writeJSON(w, http.StatusOK, app.autoAuthStateSnapshot())
}

func (app *application) handleAutoAuthDevice(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if app.autoAuth == nil {
		writeError(w, http.StatusServiceUnavailable, i18n.AutoAuthUnavailable)
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/api/auto-auth/devices/")
	parts := strings.Split(rest, "/")
	if len(parts) < 1 || len(parts) > 2 || !udidPattern.MatchString(parts[0]) {
		writeError(w, http.StatusBadRequest, i18n.InvalidUDID)
		return
	}
	udid := parts[0]
	action := ""
	if len(parts) == 2 {
		action = parts[1]
	}

	switch {
	case action == "" && r.Method == http.MethodPatch:
		if app.rejectRemovedDeviceOperation(w, udid) {
			return
		}
		var req autoAuthPatchRequest
		if err := decodeRequestJSON(r, &req); err != nil {
			writeOperationError(w, http.StatusBadRequest, err, i18n.InvalidJSON)
			return
		}
		if _, err := app.autoAuth.patchDevice(udid, req); err != nil {
			writeAutoAuthError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"code":   i18n.AutoAuthUpdated,
			"device": app.autoAuthDeviceSnapshot(udid),
		})

	case action == "" && r.Method == http.MethodDelete:
		// Revocation is always allowed even if the device is offline or removed (RT-06).
		if err := app.autoAuth.revokeDevice(udid); err != nil {
			writeAutoAuthError(w, err)
			return
		}
		writeSuccess(w, i18n.AutoAuthRevoked)

	case action == "import" && r.Method == http.MethodPost:
		if app.rejectRemovedDeviceOperation(w, udid) {
			return
		}
		raw, err := io.ReadAll(io.LimitReader(r.Body, 16<<10+1))
		if err != nil {
			writeError(w, http.StatusBadRequest, i18n.RequestReadFailed)
			return
		}
		if len(raw) > 16<<10 {
			writeError(w, http.StatusRequestEntityTooLarge, i18n.RequestTooLarge)
			return
		}
		if forbidden, err := checkForbiddenSecretKeys(raw); err != nil {
			writeError(w, http.StatusBadRequest, i18n.AutoAuthInvalidBundle)
			return
		} else if forbidden {
			writeError(w, http.StatusBadRequest, i18n.AutoAuthForbiddenSecret)
			return
		}
		var req autoAuthImportRequest
		if err := decodeStrictJSON(raw, &req); err != nil {
			writeError(w, http.StatusBadRequest, i18n.AutoAuthInvalidBundle)
			return
		}
		if _, err := app.autoAuth.importBundle(udid, req); err != nil {
			writeAutoAuthError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"code":   i18n.AutoAuthBound,
			"device": app.autoAuthDeviceSnapshot(udid),
		})

	case action == "clear-cooldown" && r.Method == http.MethodPost:
		if app.rejectRemovedDeviceOperation(w, udid) {
			return
		}
		if err := app.autoAuth.clearCooldown(udid); err != nil {
			writeAutoAuthError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"code":   i18n.AutoAuthCooldownCleared,
			"device": app.autoAuthDeviceSnapshot(udid),
		})

	case action == "probe" && r.Method == http.MethodPost:
		if app.rejectRemovedDeviceOperation(w, udid) {
			return
		}
		tele, err := app.autoAuth.probeDevice(r.Context(), udid)
		if err != nil {
			writeAutoAuthError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":     true,
			"probe":  tele,
			"device": app.autoAuthDeviceSnapshot(udid),
		})

	default:
		writeError(w, http.StatusMethodNotAllowed, i18n.MethodNotAllowed)
	}
}

func (app *application) autoAuthStateSnapshot() autoAuthStateResponse {
	resp := autoAuthStateResponse{
		AllowCIDRs: []string{},
		Devices:    []autoAuthDeviceView{},
	}
	if app.autoAuth == nil {
		return resp
	}
	resp.SecretStoreAvailable = app.autoAuth.secretStoreAvailable()
	resp.ConfigLoadFailed = app.autoAuth.hasLoadError()
	for _, p := range app.autoAuth.allowCIDRs {
		resp.AllowCIDRs = append(resp.AllowCIDRs, p.String())
	}

	known := make(map[string]struct{})
	app.mu.RLock()
	for udid, d := range app.devices {
		if d != nil && !app.deviceRemovalPending[udid] {
			known[udid] = struct{}{}
		}
	}
	for udid, c := range app.configs {
		if c != nil && c.RemovedAt == nil && !app.deviceRemovalPending[udid] {
			known[udid] = struct{}{}
		}
	}
	app.mu.RUnlock()

	app.autoAuth.mu.RLock()
	for udid := range app.autoAuth.configs {
		known[udid] = struct{}{}
	}
	app.autoAuth.mu.RUnlock()

	udids := make([]string, 0, len(known))
	for udid := range known {
		udids = append(udids, udid)
	}
	sort.Strings(udids)
	for _, udid := range udids {
		resp.Devices = append(resp.Devices, app.autoAuthDeviceSnapshot(udid))
	}
	return resp
}

func (app *application) autoAuthDeviceSnapshot(udid string) autoAuthDeviceView {
	view := autoAuthDeviceView{
		UDID:              udid,
		Name:              udid,
		DeviceIDHash:      autoauth.DeviceIDHash(udid),
		PreUnlockDelaySec: autoAuthDefaultDelaySec,
		FuseMax:           2,
	}
	app.mu.RLock()
	if d := app.devices[udid]; d != nil {
		if d.Name != "" {
			view.Name = d.Name
		}
		view.Online = d.IsOnline
	} else if c := app.configs[udid]; c != nil && c.Name != "" {
		view.Name = c.Name
	}
	app.mu.RUnlock()

	if app.autoAuth == nil {
		return view
	}
	app.autoAuth.mu.RLock()
	cfg, ok := app.autoAuth.configs[udid]
	rt := app.autoAuth.runtime[udid]
	now := app.autoAuth.now()
	app.autoAuth.mu.RUnlock()
	if !ok {
		return view
	}
	view.Configured = true
	view.Enabled = cfg.Enabled
	view.Receiver = cfg.Receiver
	view.Endpoint = cfg.Endpoint
	view.TLSMode = cfg.TLSMode
	view.SPKISHA256 = cfg.SPKISHA256
	view.ReplayMode = cfg.ReplayMode
	view.KeyID = cfg.KeyID
	view.PasscodeMode = cfg.PasscodeMode
	view.AllowInsecureHTTP = cfg.AllowInsecureHTTP
	view.AllowedSources = append([]string(nil), cfg.AllowedSources...)
	view.PreUnlockDelaySec = cfg.PreUnlockDelaySec
	view.FuseCount = rt.FuseCount
	if rt.FuseMax > 0 {
		view.FuseMax = rt.FuseMax
	}
	view.FuseLocked = rt.FuseLocked
	if !rt.CooldownUntil.IsZero() && now.Before(rt.CooldownUntil) {
		view.CooldownUntil = app.inDeploymentTime(rt.CooldownUntil).Format(time.RFC3339)
	}
	view.LastProbe = rt.LastProbe
	return view
}

func checkForbiddenSecretKeys(raw []byte) (bool, error) {
	var anyObj any
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(&anyObj); err != nil {
		return false, err
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return false, errors.New("trailing JSON content")
	}
	var walk func(any) bool
	walk = func(v any) bool {
		switch x := v.(type) {
		case map[string]any:
			for k, val := range x {
				if _, bad := forbiddenAutoAuthBundleKeys[strings.ToLower(k)]; bad {
					return true
				}
				if walk(val) {
					return true
				}
			}
		case []any:
			for _, item := range x {
				if walk(item) {
					return true
				}
			}
		}
		return false
	}
	return walk(anyObj), nil
}

func writeAutoAuthError(w http.ResponseWriter, err error) {
	status := http.StatusBadRequest
	var coded *i18n.Error
	if errors.As(err, &coded) {
		switch coded.Code {
		case i18n.AutoAuthUnavailable:
			status = http.StatusServiceUnavailable
		case i18n.AutoAuthNotConfigured:
			status = http.StatusNotFound
		case i18n.AutoAuthSaveFailed:
			status = http.StatusInternalServerError
		case i18n.AutoAuthProbeFailed:
			status = http.StatusBadGateway
		}
		writeError(w, status, coded.Code)
		return
	}
	writeOperationError(w, http.StatusInternalServerError, err, i18n.OperationFailed)
}
