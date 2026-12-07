package relay

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"wanctl/internal/eventlog"
	"wanctl/internal/notify"
	"wanctl/internal/protocol"
)

// Empty cannot be a registered device name and is the health key for relay-only
// account events and test notifications.
const relayNotifyHealthDevice = ""

type publicNotifyWebhook struct {
	Configured       bool          `json:"configured"`
	URL              string        `json:"url,omitempty"`
	Format           string        `json:"format"`
	Keyword          string        `json:"keyword,omitempty"`
	SecretSet        bool          `json:"secret_set"`
	OnApproval       bool          `json:"on_approval"`
	OnExec           bool          `json:"on_exec"`
	OnLifecycle      bool          `json:"on_lifecycle"`
	OnSecurity       bool          `json:"on_security"`
	ExecFailuresOnly bool          `json:"exec_failures_only"`
	IncludeDetail    bool          `json:"include_detail"`
	UpdatedAt        time.Time     `json:"updated_at,omitempty"`
	Health           *NotifyHealth `json:"health,omitempty"`
}

func publicNotifyConfig(cfg NotifyWebhook, configured, fullURL bool, health *NotifyHealth) publicNotifyWebhook {
	u := cfg.URL
	if configured && !fullURL {
		u = notify.MaskURL(u)
	}
	return publicNotifyWebhook{
		Configured: configured, URL: u, Format: cfg.Format, Keyword: cfg.Keyword,
		SecretSet: cfg.Secret != "", OnApproval: cfg.OnApproval, OnExec: cfg.OnExec,
		OnLifecycle: cfg.OnLifecycle, OnSecurity: cfg.OnSecurity,
		ExecFailuresOnly: cfg.ExecFailuresOnly, IncludeDetail: cfg.IncludeDetail,
		UpdatedAt: cfg.UpdatedAt, Health: health,
	}
}

func (r *Relay) requireNotifyStore(w http.ResponseWriter) bool {
	if r.notifyStore == nil {
		http.Error(w, "notification store is not configured", http.StatusServiceUnavailable)
		return false
	}
	return true
}

func peekBodyNamespace(w http.ResponseWriter, req *http.Request) (string, bool) {
	var body struct {
		Namespace string `json:"namespace"`
	}
	if err := peekJSONBody(req, &body); err != nil || strings.TrimSpace(body.Namespace) == "" {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return "", false
	}
	return strings.TrimSpace(body.Namespace), true
}

func (r *Relay) userNotify(w http.ResponseWriter, req *http.Request) {
	namespace, ok := r.requireUserStore(w, req)
	if !ok {
		return
	}
	switch req.Method {
	case http.MethodGet:
		r.getNotifyWebhook(w, namespace)
	case http.MethodPost:
		r.writeNotifyWebhook(w, req, namespace)
	default:
		methodNotAllowed(w, http.MethodGet, http.MethodPost)
	}
}

func (r *Relay) userNotifyTest(w http.ResponseWriter, req *http.Request) {
	namespace, ok := r.requireUserStore(w, req)
	if !ok || !requireMethod(w, req, http.MethodPost) {
		return
	}
	r.testNotifyWebhook(req.Context(), w, namespace)
}

func (r *Relay) userDeviceNotify(w http.ResponseWriter, req *http.Request) {
	if namespace, ok := r.requireUserStore(w, req); ok {
		r.deviceNotify(w, req, namespace)
	}
}

func (r *Relay) adminNotify(w http.ResponseWriter, req *http.Request) {
	if !r.requireAdminStore(w, req) {
		return
	}
	switch req.Method {
	case http.MethodGet:
		if namespace, ok := requireQueryParam(w, req, "namespace"); ok {
			r.getNotifyWebhook(w, namespace)
		}
	case http.MethodPost:
		if namespace, ok := peekBodyNamespace(w, req); ok {
			r.writeNotifyWebhook(w, req, namespace)
		}
	default:
		methodNotAllowed(w, http.MethodGet, http.MethodPost)
	}
}

func (r *Relay) adminNotifyTest(w http.ResponseWriter, req *http.Request) {
	if !r.requireAdminStore(w, req) || !requireMethod(w, req, http.MethodPost) {
		return
	}
	if ns, ok := decodeNamespace(w, req); ok {
		r.testNotifyWebhook(req.Context(), w, ns)
	}
}

func (r *Relay) adminDeviceNotify(w http.ResponseWriter, req *http.Request) {
	if !r.requireAdminStore(w, req) {
		return
	}
	var namespace string
	var ok bool
	if req.Method == http.MethodPost {
		namespace, ok = peekBodyNamespace(w, req)
	} else {
		namespace, ok = requireQueryParam(w, req, "namespace")
	}
	if !ok {
		return
	}
	r.deviceNotify(w, req, namespace)
}

func (r *Relay) getNotifyWebhook(w http.ResponseWriter, namespace string) {
	if !r.requireNotifyStore(w) {
		return
	}
	cfg, configured, err := r.notifyStore.GetNotifyWebhook(namespace)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	health, found, err := r.notifyStore.GetNotifyHealth(namespace, relayNotifyHealthDevice)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	var healthPtr *NotifyHealth
	if found {
		healthPtr = &health
	}
	writeJSON(w, publicNotifyConfig(cfg, configured, false, healthPtr))
}

type notifyWebhookUpdate struct {
	URL              *string `json:"url"`
	Format           *string `json:"format"`
	Keyword          *string `json:"keyword"`
	Secret           *string `json:"secret"`
	OnApproval       *bool   `json:"on_approval"`
	OnExec           *bool   `json:"on_exec"`
	OnLifecycle      *bool   `json:"on_lifecycle"`
	OnSecurity       *bool   `json:"on_security"`
	ExecFailuresOnly *bool   `json:"exec_failures_only"`
	IncludeDetail    *bool   `json:"include_detail"`
	Delete           bool    `json:"delete"`
}

func (r *Relay) writeNotifyWebhook(w http.ResponseWriter, req *http.Request, namespace string) {
	if !r.requireNotifyStore(w) {
		return
	}
	var body notifyWebhookUpdate
	if !decodeJSON(w, req, &body) {
		return
	}
	if body.Delete {
		err := r.notifyStore.DeleteNotifyWebhook(namespace)
		writeJSONOrError(w, publicNotifyConfig(defaultNotifyWebhook(namespace), false, false, nil), err)
		return
	}
	cfg, configured, err := r.notifyStore.GetNotifyWebhook(namespace)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if !configured {
		cfg = defaultNotifyWebhook(namespace)
	}
	applyNotifyUpdate(&cfg, body)
	if cfg.URL == "" {
		http.Error(w, "url required for a new webhook configuration", http.StatusBadRequest)
		return
	}
	dst := notify.Destination{URL: cfg.URL, Format: cfg.Format, Keyword: cfg.Keyword, Secret: cfg.Secret}
	if err := notify.ValidateDestination(dst); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	cfg, err = r.notifyStore.UpsertNotifyWebhook(cfg)
	writeJSONOrError(w, publicNotifyConfig(cfg, true, true, nil), err)
}

func applyNotifyUpdate(cfg *NotifyWebhook, body notifyWebhookUpdate) {
	setTrimmed := func(dst *string, src *string) {
		if src != nil {
			*dst = strings.TrimSpace(*src)
		}
	}
	setBool := func(dst *bool, src *bool) {
		if src != nil {
			*dst = *src
		}
	}
	setTrimmed(&cfg.URL, body.URL)
	setTrimmed(&cfg.Format, body.Format)
	setTrimmed(&cfg.Keyword, body.Keyword)
	setTrimmed(&cfg.Secret, body.Secret)
	setBool(&cfg.OnApproval, body.OnApproval)
	setBool(&cfg.OnExec, body.OnExec)
	setBool(&cfg.OnLifecycle, body.OnLifecycle)
	setBool(&cfg.OnSecurity, body.OnSecurity)
	setBool(&cfg.ExecFailuresOnly, body.ExecFailuresOnly)
	setBool(&cfg.IncludeDetail, body.IncludeDetail)
}

func (r *Relay) deviceNotify(w http.ResponseWriter, req *http.Request, namespace string) {
	if !r.requireNotifyStore(w) {
		return
	}
	switch req.Method {
	case http.MethodGet:
		device, ok := requireQueryParam(w, req, "device")
		if !ok {
			return
		}
		cfg, _, err := r.notifyStore.GetDeviceNotify(namespace, device)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		health, found, err := r.notifyStore.GetNotifyHealth(namespace, device)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		response := struct {
			DeviceNotify
			Health *NotifyHealth `json:"health,omitempty"`
		}{DeviceNotify: cfg}
		if found {
			response.Health = &health
		}
		writeJSON(w, response)
	case http.MethodPost:
		var body struct {
			Device  string `json:"device"`
			Enabled bool   `json:"enabled"`
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil || strings.TrimSpace(body.Device) == "" {
			http.Error(w, "invalid JSON body", http.StatusBadRequest)
			return
		}
		cfg, err := r.notifyStore.UpsertDeviceNotify(DeviceNotify{
			Namespace: namespace, Device: strings.TrimSpace(body.Device), Enabled: body.Enabled,
		})
		writeJSONOrError(w, cfg, err)
	default:
		methodNotAllowed(w, http.MethodGet, http.MethodPost)
	}
}

func (r *Relay) testNotifyWebhook(ctx context.Context, w http.ResponseWriter, namespace string) {
	if r.notifyStore == nil || r.notifySend == nil {
		http.Error(w, "notification delivery is not configured", http.StatusServiceUnavailable)
		return
	}
	cfg, configured, err := r.notifyStore.GetNotifyWebhook(namespace)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if !configured {
		http.Error(w, "webhook is not configured", http.StatusConflict)
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	event := notify.Event{
		Event: "notify.test", Namespace: namespace, TS: time.Now().UTC(),
		Message: "wanctl test notification",
	}
	result, sendErr := r.deliver(ctx, cfg, relayNotifyHealthDevice, event)
	response := map[string]any{
		"http_status": result.HTTPStatus, "provider_code": result.ProviderCode,
		"provider_message": deliveryTextSummary(cfg, result.ProviderMessage), "attempts": result.Attempts,
	}
	if sendErr != nil {
		response["error"] = deliveryErrorSummary(cfg, sendErr)
	}
	writeJSON(w, response)
}

func (r *Relay) dispatchDeviceEvent(namespace, device string, build func(NotifyWebhook) (notify.Event, bool)) {
	if r.notifyStore == nil || r.notifySend == nil {
		return
	}
	go func() {
		deviceCfg, found, err := r.notifyStore.GetDeviceNotify(namespace, device)
		if err != nil || !found || !deviceCfg.Enabled {
			return
		}
		cfg, configured, err := r.notifyStore.GetNotifyWebhook(namespace)
		if err != nil || !configured {
			return
		}
		event, ok := build(cfg)
		if !ok {
			return
		}
		if _, err := r.deliver(context.Background(), cfg, device, event); err != nil {
			logDeliveryFailure(cfg, event, namespace, device, err)
		}
	}()
}

func (r *Relay) emitDeviceEvent(namespace, device string, event notify.Event) {
	r.dispatchDeviceEvent(namespace, device, func(cfg NotifyWebhook) (notify.Event, bool) {
		event.Namespace, event.Device = namespace, device
		if event.TS.IsZero() {
			event.TS = time.Now().UTC()
		}
		return event, notifyEventEnabled(cfg, event)
	})
}

// emitAccountEvent handles events with no per-device switch (friend requests, new enrollments).
func (r *Relay) emitAccountEvent(namespace string, event notify.Event) {
	if r.notifyStore == nil || r.notifySend == nil {
		return
	}
	go func() {
		cfg, configured, err := r.notifyStore.GetNotifyWebhook(namespace)
		if err != nil || !configured || !notifyEventEnabled(cfg, event) {
			return
		}
		event.Namespace = namespace
		if event.TS.IsZero() {
			event.TS = time.Now().UTC()
		}
		if _, err := r.deliver(context.Background(), cfg, relayNotifyHealthDevice, event); err != nil {
			log.Printf("relay: webhook %s for %s failed: %s", event.Event, namespace, deliveryErrorSummary(cfg, err))
		}
	}()
}

func (r *Relay) deliver(ctx context.Context, cfg NotifyWebhook, healthDevice string, event notify.Event) (notify.Result, error) {
	dst := notify.Destination{URL: cfg.URL, Format: cfg.Format, Keyword: cfg.Keyword, Secret: cfg.Secret}
	result, err := r.notifySend.Send(ctx, dst, event)
	if result.Dropped && result.Attempts == 0 {
		return result, err
	}
	health := NotifyHealth{
		Namespace: namespaceOr(event.Namespace, cfg.Namespace), Device: healthDevice,
		AttemptedAt: time.Now().UTC(), HTTPStatus: result.HTTPStatus,
		ProviderCode: result.ProviderCode, Result: "success",
	}
	if err != nil {
		health.Result = "failure"
		health.Error = deliveryErrorSummary(cfg, err)
		health.ConsecutiveFailures = 1
	}
	if recordErr := r.notifyStore.RecordNotifyHealth(health); recordErr != nil {
		log.Printf("relay: record webhook health for %s/%s: %v", health.Namespace, health.Device, recordErr)
	}
	return result, err
}

func namespaceOr(eventNS, configNS string) string {
	if eventNS != "" {
		return eventNS
	}
	return configNS
}

func deliveryErrorSummary(cfg NotifyWebhook, err error) string {
	if err == nil {
		return ""
	}
	return deliveryTextSummary(cfg, err.Error())
}

func deliveryTextSummary(cfg NotifyWebhook, text string) string {
	summary := text
	credentials := []string{cfg.URL, cfg.Secret}
	if parsed, err := url.Parse(cfg.URL); err == nil {
		for _, values := range parsed.Query() {
			credentials = append(credentials, values...)
		}
		credentials = append(credentials, path.Base(parsed.Path))
	}
	for _, credential := range credentials {
		if len(credential) >= 4 {
			summary = strings.ReplaceAll(summary, credential, "[REDACTED]")
		}
	}
	summary = eventlog.RedactText(summary)
	const maxLen = 512
	if len(summary) > maxLen {
		summary = strings.ToValidUTF8(summary[:maxLen], "")
	}
	return summary
}

func notifyEventEnabled(cfg NotifyWebhook, event notify.Event) bool {
	switch {
	case strings.HasPrefix(event.Event, "approval."):
		return cfg.OnApproval
	case strings.HasPrefix(event.Event, "exec."):
		return cfg.OnExec && (!cfg.ExecFailuresOnly || event.Exit == nil || *event.Exit != 0)
	case strings.HasPrefix(event.Event, "device."):
		return cfg.OnLifecycle
	case event.Event == "pairing.requested", strings.HasPrefix(event.Event, "trust."),
		strings.HasPrefix(event.Event, "enroll."), strings.HasPrefix(event.Event, "friend."),
		strings.HasPrefix(event.Event, "access."):
		return cfg.OnSecurity
	case event.Event == "notify.test", event.Event == "notify.throttled":
		return true
	default:
		return false
	}
}

type deviceCreatedStore interface {
	UpsertDeviceCreated(namespace, name, fingerprint string) bool
}

func (r *Relay) recordDeviceRegistration(namespace, device, fingerprint string) bool {
	if r.admin == nil {
		return false
	}
	if store, ok := r.admin.(deviceCreatedStore); ok {
		return store.UpsertDeviceCreated(namespace, device, fingerprint)
	}
	r.admin.UpsertDevice(namespace, device, fingerprint)
	return false
}

func (r *Relay) recordLegacyDeviceRegistration(namespace, device, fingerprint, name string) (bool, error) {
	if err := r.allowLegacyRegistration(namespace, device); err != nil {
		return false, err
	}
	if r.admin == nil && r.upstreamStore != nil {
		return r.upstreamStore.RegisterDevice(protocol.NodeRegisterDeviceRequest{
			Namespace:   namespace,
			Device:      device,
			Name:        name,
			Fingerprint: fingerprint,
			Legacy:      true,
		})
	}
	return r.recordDeviceRegistration(namespace, device, fingerprint), nil
}

func onlineEvent(device string) notify.Event {
	return notify.Event{Event: "device.online", Message: device + " is online"}
}

func offlineEvent(device string) notify.Event {
	return notify.Event{Event: "device.offline", Message: device + " is offline"}
}

func enrollEvent(device string) notify.Event {
	return notify.Event{Event: "enroll.completed", Device: device, Message: device + " joined the namespace"}
}
