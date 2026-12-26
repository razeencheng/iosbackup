package notification

import (
	"context"
	"fmt"
	"log"
	"net/netip"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"iosbackup/internal/i18n"
)

const (
	defaultWorkerCount = 4
	defaultQueueSize   = 100
	maxWorkerCount     = 16
	maxQueueSize       = 1000
)

// Options 提供不依赖应用层的时钟、日志与队列配置。
type Options struct {
	Now         func() time.Time
	Logf        func(format string, args ...any)
	WorkerCount int
	QueueSize   int
}

// Manager 以有界队列异步扇出通知。
type Manager struct {
	notifiers             []Notifier
	enabled               bool
	language              string
	notificationRules     map[string][]string
	notificationTemplates map[string]string
	mu                    sync.RWMutex
	queue                 chan job
	ctx                   context.Context
	cancel                context.CancelFunc
	workers               sync.WaitGroup
	dropped               atomic.Uint64
	closed                atomic.Bool
	closeOnce             sync.Once
	now                   func() time.Time
	logf                  func(format string, args ...any)
}

type job struct {
	notifier Notifier
	message  Message
	result   chan<- Delivery
}

// NewManager 创建一个通知管理器。
func NewManager(options Options) *Manager {
	workerCount := options.WorkerCount
	if workerCount == 0 {
		workerCount = defaultWorkerCount
	}
	if workerCount < 1 {
		workerCount = 1
	}
	if workerCount > maxWorkerCount {
		workerCount = maxWorkerCount
	}
	queueSize := options.QueueSize
	if queueSize == 0 {
		queueSize = defaultQueueSize
	}
	if queueSize < 1 {
		queueSize = 1
	}
	if queueSize > maxQueueSize {
		queueSize = maxQueueSize
	}
	now := options.Now
	if now == nil {
		now = time.Now
	}
	logf := options.Logf
	if logf == nil {
		logf = log.Printf
	}
	ctx, cancel := context.WithCancel(context.Background())
	manager := &Manager{
		notifiers:             make([]Notifier, 0),
		enabled:               true,
		language:              "zh-CN",
		notificationRules:     make(map[string][]string),
		notificationTemplates: MergeTemplates(nil),
		queue:                 make(chan job, queueSize),
		ctx:                   ctx,
		cancel:                cancel,
		now:                   now,
		logf:                  logf,
	}
	for i := 0; i < workerCount; i++ {
		manager.workers.Add(1)
		go manager.worker()
	}
	return manager
}

func (manager *Manager) worker() {
	defer manager.workers.Done()
	for {
		if manager.ctx.Err() != nil {
			return
		}
		select {
		case <-manager.ctx.Done():
			return
		case work := <-manager.queue:
			delivery := Delivery{Notifier: work.notifier.GetName()}
			if err := work.notifier.Send(&work.message); err != nil {
				delivery.Error = err.Error()
				manager.logf("event=notification.delivery_failed notifier=%s error=%v", work.notifier.GetName(), err)
			} else {
				manager.logf("event=notification.delivery_succeeded notifier=%s type=%s", work.notifier.GetName(), work.message.Type)
			}
			if work.result != nil {
				work.result <- delivery
			}
		}
	}
}

// AddNotifier 添加并验证通知器。
func (manager *Manager) AddNotifier(notifier Notifier) error {
	if isNilNotifier(notifier) {
		return fmt.Errorf("notifier must not be nil")
	}
	if err := notifier.Validate(); err != nil {
		return fmt.Errorf("notifier %s validation failed: %w", notifier.GetName(), err)
	}
	manager.mu.Lock()
	manager.notifiers = append(manager.notifiers, notifier)
	manager.mu.Unlock()
	manager.logf("event=notification.notifier_added notifier=%s", notifier.GetName())
	return nil
}

func isNilNotifier(notifier Notifier) bool {
	if notifier == nil {
		return true
	}
	value := reflect.ValueOf(notifier)
	switch value.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return value.IsNil()
	default:
		return false
	}
}

// SetRules 设置通知规则并隔离调用者后续修改。
func (manager *Manager) SetRules(rules map[string][]string) {
	manager.mu.Lock()
	defer manager.mu.Unlock()
	manager.notificationRules = CloneRules(rules)
}

func (manager *Manager) SetNotificationRules(rules map[string][]string) { manager.SetRules(rules) }

// Rules 返回通知规则副本。
func (manager *Manager) Rules() map[string][]string {
	manager.mu.RLock()
	defer manager.mu.RUnlock()
	return CloneRules(manager.notificationRules)
}

func (manager *Manager) GetNotificationRules() map[string][]string { return manager.Rules() }

// SetTemplates 校验并设置通知模板。
func (manager *Manager) SetTemplates(templates map[string]string) error {
	if err := ValidateTemplates(templates); err != nil {
		return err
	}
	manager.mu.Lock()
	defer manager.mu.Unlock()
	manager.notificationTemplates = MergeTemplates(templates)
	return nil
}

func (manager *Manager) SetNotificationTemplates(templates map[string]string) error {
	return manager.SetTemplates(templates)
}

// Templates 返回通知模板副本。
func (manager *Manager) Templates() map[string]string {
	manager.mu.RLock()
	defer manager.mu.RUnlock()
	return CloneStringMap(manager.notificationTemplates)
}

func (manager *Manager) GetNotificationTemplates() map[string]string { return manager.Templates() }

// Send 保持业务发送的异步 best-effort 语义；队列满时立即丢弃并计数。
func (manager *Manager) Send(message *Message) {
	if manager == nil {
		return
	}
	targets, messageCopy := manager.deliveryTargets(message)
	if len(targets) == 0 {
		if message != nil {
			manager.logf("event=notification.no_targets type=%s action=skip", message.Type)
		}
		return
	}
	for _, notifier := range targets {
		work := job{notifier: notifier, message: CloneMessage(messageCopy)}
		select {
		case manager.queue <- work:
		default:
			manager.dropped.Add(1)
		}
	}
}

// SendAndWait 通过同一有界队列发送，并等待实际发送结果。
func (manager *Manager) SendAndWait(ctx context.Context, message *Message) SendResult {
	result := SendResult{Deliveries: []Delivery{}}
	if manager == nil {
		return result
	}
	if ctx == nil {
		ctx = context.Background()
	}
	targets, messageCopy := manager.deliveryTargets(message)
	if len(targets) == 0 {
		return result
	}
	results := make(chan Delivery, len(targets))
	for _, notifier := range targets {
		work := job{notifier: notifier, message: CloneMessage(messageCopy), result: results}
		select {
		case manager.queue <- work:
			result.Attempted++
		case <-ctx.Done():
			result.Failed++
			result.Deliveries = append(result.Deliveries, Delivery{Notifier: notifier.GetName(), Error: ctx.Err().Error()})
			return result
		}
	}
	for received := 0; received < result.Attempted; received++ {
		select {
		case delivery := <-results:
			result.Deliveries = append(result.Deliveries, delivery)
			if delivery.Error == "" {
				result.Succeeded++
			} else {
				result.Failed++
			}
		case <-ctx.Done():
			result.Failed += result.Attempted - received
			return result
		}
	}
	return result
}

func (manager *Manager) deliveryTargets(message *Message) ([]Notifier, Message) {
	if message == nil || manager.closed.Load() {
		return nil, Message{}
	}
	manager.mu.RLock()
	enabled := manager.enabled
	notifiers := append([]Notifier(nil), manager.notifiers...)
	rules := CloneRules(manager.notificationRules)
	templates := CloneStringMap(manager.notificationTemplates)
	language := manager.language
	manager.mu.RUnlock()
	if !enabled {
		return nil, Message{}
	}
	messageCopy := CloneMessage(*message)
	messageCopy.Timestamp = manager.now()
	messageCopy = localizeMessage(messageCopy, language)
	messageCopy.Content = renderTemplate(messageCopy, templates)
	allowed, exists := rules[string(message.Type)]
	if !exists || len(allowed) == 0 {
		manager.logf("event=notification.no_rule type=%s action=skip", message.Type)
		return nil, messageCopy
	}
	allowedSet := make(map[string]bool, len(allowed))
	for _, name := range allowed {
		allowedSet[name] = true
	}
	targets := make([]Notifier, 0, len(notifiers))
	for _, notifier := range notifiers {
		if notifier.IsEnabled() && allowedSet[notifier.GetName()] {
			targets = append(targets, notifier)
		}
	}
	return targets, messageCopy
}

func (manager *Manager) Dropped() uint64 {
	if manager == nil {
		return 0
	}
	return manager.dropped.Load()
}

func (manager *Manager) IsEnabled() bool {
	if manager == nil {
		return false
	}
	manager.mu.RLock()
	defer manager.mu.RUnlock()
	return manager.enabled
}

// Close 可重复调用；它停止接收和处理新任务，并等待正在执行的通知器返回。
func (manager *Manager) Close() {
	if manager == nil {
		return
	}
	manager.closeOnce.Do(func() {
		manager.closed.Store(true)
		manager.cancel()
		manager.workers.Wait()
	})
}

func (manager *Manager) Enable() {
	if manager == nil {
		return
	}
	manager.mu.Lock()
	manager.enabled = true
	manager.mu.Unlock()
	manager.logf("event=notification.enabled")
}

func (manager *Manager) Disable() {
	if manager == nil {
		return
	}
	manager.mu.Lock()
	manager.enabled = false
	manager.mu.Unlock()
	manager.logf("event=notification.disabled")
}

func (manager *Manager) GetNotifiers() []map[string]interface{} {
	if manager == nil {
		return nil
	}
	manager.mu.RLock()
	defer manager.mu.RUnlock()
	result := make([]map[string]interface{}, 0, len(manager.notifiers))
	for _, notifier := range manager.notifiers {
		result = append(result, map[string]interface{}{"name": notifier.GetName(), "enabled": notifier.IsEnabled()})
	}
	return result
}

func (manager *Manager) SendBackupStart(deviceName, deviceUDID string) {
	manager.Send(&Message{Type: BackupStart, Level: LevelInfo, EventCode: string(BackupStart), DeviceName: deviceName, DeviceUDID: deviceUDID})
}

func (manager *Manager) SendBackupWaitingAuthorization(deviceName, deviceUDID string, timeout time.Duration) {
	manager.SendBackupWaitingAuthorizationMode(deviceName, deviceUDID, timeout, false)
}

// SendBackupWaitingAuthorizationMode 根据触发方式选择 Bark 级别：
// 手动备份用 timeSensitive 即时穿透提醒，夜间/定时自动备份用 active 避免未经允许穿透睡眠专注模式。
func (manager *Manager) SendBackupWaitingAuthorizationMode(deviceName, deviceUDID string, timeout time.Duration, automatic bool) {
	secs := int64(timeout / time.Second)
	if timeout > 0 && secs == 0 {
		secs = 1
	}
	barkLevel := "timeSensitive"
	if automatic {
		barkLevel = "active"
	}
	manager.Send(&Message{
		Type:       BackupWaitingAuthorization,
		Level:      LevelWarning,
		EventCode:  string(BackupWaitingAuthorization),
		DeviceName: deviceName,
		DeviceUDID: deviceUDID,
		BarkLevel:  barkLevel,
		BarkGroup:  "iosbackup-auth",
		Params:     map[string]string{"timeout_seconds": strconv.FormatInt(secs, 10)},
	})
}

// HasDeliveryTargets 报告通知管理器当前已启用且至少存在一个已启用并匹配指定事件规则的通知渠道。
func (manager *Manager) HasDeliveryTargets(event Type) bool {
	if manager == nil || manager.closed.Load() {
		return false
	}
	manager.mu.RLock()
	defer manager.mu.RUnlock()
	if !manager.enabled {
		return false
	}
	names := manager.notificationRules[string(event)]
	if len(names) == 0 {
		return false
	}
	allowed := make(map[string]bool, len(names))
	for _, name := range names {
		allowed[name] = true
	}
	for _, notifier := range manager.notifiers {
		if notifier != nil && notifier.IsEnabled() && allowed[notifier.GetName()] {
			return true
		}
	}
	return false
}

func (manager *Manager) SendBackupStale(deviceName, deviceUDID string, daysSinceBackup, thresholdDays int) {
	if daysSinceBackup < 0 {
		daysSinceBackup = 0
	}
	if thresholdDays < 1 {
		thresholdDays = 1
	}
	manager.Send(&Message{
		Type:       BackupStale,
		Level:      LevelWarning,
		EventCode:  string(BackupStale),
		DeviceName: deviceName,
		DeviceUDID: deviceUDID,
		BarkGroup:  "iosbackup-stale",
		Params: map[string]string{
			"days_since_backup":    strconv.Itoa(daysSinceBackup),
			"stale_threshold_days": strconv.Itoa(thresholdDays),
		},
	})
}

func (manager *Manager) SendBackupSuccess(deviceName, deviceUDID string) {
	manager.Send(&Message{Type: BackupSuccess, Level: LevelInfo, EventCode: string(BackupSuccess), DeviceName: deviceName, DeviceUDID: deviceUDID})
}

func (manager *Manager) SendBackupFailed(deviceName, deviceUDID, reason string) {
	manager.Send(&Message{Type: BackupFailed, Level: LevelError, EventCode: string(BackupFailed), DeviceName: deviceName, DeviceUDID: deviceUDID, ExtraFields: map[string]string{"reason": reason}})
}

func (manager *Manager) SendDeviceOnline(deviceName, deviceUDID string) {
	manager.Send(&Message{Type: DeviceOnline, Level: LevelInfo, EventCode: string(DeviceOnline), DeviceName: deviceName, DeviceUDID: deviceUDID})
}

func (manager *Manager) SendDeviceOffline(deviceName, deviceUDID string) {
	manager.Send(&Message{Type: DeviceOffline, Level: LevelWarning, EventCode: string(DeviceOffline), DeviceName: deviceName, DeviceUDID: deviceUDID})
}

func (manager *Manager) SendSystemError(title, content string) {
	manager.Send(&Message{Type: SystemError, Level: LevelError, EventCode: string(SystemError), ExtraFields: map[string]string{"diagnostics": title + ": " + content}})
}

var templateVariablePattern = regexp.MustCompile(`\$\{([a-z_][a-z0-9_]*)\}`)

// DefaultTemplates preserves the legacy Chinese examples for existing callers.
// Persisted configuration uses MergeTemplates instead, so empty means built-in.
func DefaultTemplates() map[string]string { return defaultTemplatesFor("zh-CN") }

func MergeTemplates(templates map[string]string) map[string]string {
	merged := make(map[string]string)
	for event := range defaultTemplatesFor("zh-CN") {
		merged[event] = ""
	}
	for key, value := range templates {
		merged[key] = value
	}
	return merged
}

func ValidateTemplates(templates map[string]string) error {
	knownTypes := map[string]bool{
		string(BackupStart): true, string(BackupWaitingAuthorization): true,
		string(BackupStale):   true,
		string(BackupSuccess): true, string(BackupFailed): true,
		string(BackupCheckAttention): true, string(BackupHistoryAttention): true,
		string(DeviceOnline): true, string(DeviceOffline): true, string(SystemError): true,
	}
	knownVariables := map[string]bool{
		"type": true, "level": true, "title": true, "content": true, "timeout": true,
		"days_since_backup": true, "stale_threshold_days": true,
		"execution_result": true, "check_result": true, "history_result": true,
		"device_name": true, "device_udid": true, "timestamp": true, "reason": true, "diagnostics": true,
	}
	for eventType, template := range templates {
		if !knownTypes[eventType] {
			return i18n.NewError(i18n.NotificationEventUnknown, map[string]any{"setting": "notification_templates", "event": eventType})
		}
		if len(template) > 8192 {
			return i18n.NewError(i18n.NotificationTemplateLength, map[string]any{"event": eventType, "max": 8192})
		}
		for _, match := range templateVariablePattern.FindAllStringSubmatch(template, -1) {
			if !knownVariables[match[1]] {
				return i18n.NewError(i18n.NotificationTemplateVariable, map[string]any{"event": eventType, "variable": "${" + match[1] + "}"})
			}
		}
	}
	return nil
}

func renderTemplate(message Message, templates map[string]string) string {
	template := templates[string(message.Type)]
	if template == "" {
		return message.Content
	}
	values := map[string]string{
		"type": string(message.Type), "level": string(message.Level), "title": message.Title,
		"content": message.Content, "device_name": message.DeviceName, "device_udid": message.DeviceUDID,
		"timestamp": message.Timestamp.Format(time.RFC3339),
	}
	for key, value := range message.Params {
		values[key] = value
	}
	for key, value := range message.ExtraFields {
		values[key] = value
	}
	return templateVariablePattern.ReplaceAllStringFunc(template, func(variable string) string {
		name := strings.TrimSuffix(strings.TrimPrefix(variable, "${"), "}")
		return values[name]
	})
}

// ValidateRules 校验规则只引用已启用并已注册的通知器。
func ValidateRules(rules map[string][]string, notifiers []map[string]interface{}) error {
	knownTypes := map[string]bool{
		string(BackupStart): true, string(BackupWaitingAuthorization): true,
		string(BackupStale):   true,
		string(BackupSuccess): true, string(BackupFailed): true,
		string(BackupCheckAttention): true, string(BackupHistoryAttention): true,
		string(DeviceOnline): true, string(DeviceOffline): true, string(SystemError): true,
	}
	knownNotifiers := make(map[string]bool, len(notifiers))
	for _, notifier := range notifiers {
		if name, ok := notifier["name"].(string); ok {
			knownNotifiers[name] = true
		}
	}
	for messageType, names := range rules {
		if !knownTypes[messageType] {
			return i18n.NewError(i18n.NotificationEventUnknown, map[string]any{"setting": "notification_rules", "event": messageType})
		}
		seen := make(map[string]bool, len(names))
		for _, name := range names {
			if !knownNotifiers[name] {
				return i18n.NewError(i18n.NotificationRuleTargetMissing, map[string]any{"event": messageType, "channel": name})
			}
			if seen[name] {
				return i18n.NewError(i18n.NotificationRuleTargetDuplicate, map[string]any{"event": messageType, "channel": name})
			}
			seen[name] = true
		}
	}
	return nil
}

// NewManagerFromConfig 根据已由应用层解密的配置构造通知管理器。
func NewManagerFromConfig(config *Config, allowPrivate []netip.Prefix, options Options) (*Manager, error) {
	if config == nil {
		return nil, i18n.NewError(i18n.NotificationConfigRequired, nil)
	}
	language, err := NormalizeLanguage(config.Language)
	if err != nil {
		return nil, err
	}
	manager := NewManager(options)
	manager.language = language
	if err := manager.SetTemplates(config.NotificationTemplates); err != nil {
		manager.Close()
		return nil, err
	}
	if !config.Enabled {
		manager.Disable()
		return manager, nil
	}
	for _, item := range config.TelegramConfigs {
		if item.Enabled {
			if err := manager.AddNotifier(NewTelegramNotifier(item)); err != nil {
				manager.Close()
				return nil, i18n.WithNotificationChannel(err, "Telegram", item.Name)
			}
		}
	}
	for _, item := range config.EmailConfigs {
		if item.Enabled {
			if err := manager.AddNotifier(NewEmailNotifier(item)); err != nil {
				manager.Close()
				return nil, i18n.WithNotificationChannel(err, "Email", item.Name)
			}
		}
	}
	for _, item := range config.WecomConfigs {
		if item.Enabled {
			if err := manager.AddNotifier(NewWecomNotifier(item)); err != nil {
				manager.Close()
				return nil, i18n.WithNotificationChannel(err, "WeCom", item.Name)
			}
		}
	}
	for _, item := range config.BarkConfigs {
		if item.Enabled {
			if err := manager.AddNotifier(NewBarkNotifierWithAllowlist(item, allowPrivate)); err != nil {
				manager.Close()
				return nil, i18n.WithNotificationChannel(err, "Bark", item.Name)
			}
		}
	}
	for _, item := range config.WebhookConfigs {
		if item.Enabled {
			if err := manager.AddNotifier(NewWebhookNotifierWithAllowlist(item, allowPrivate)); err != nil {
				manager.Close()
				return nil, i18n.WithNotificationChannel(err, "Webhook", item.Name)
			}
		}
	}
	if err := ValidateRules(config.NotificationRules, manager.GetNotifiers()); err != nil {
		manager.Close()
		return nil, err
	}
	if err := manager.SetTemplates(config.NotificationTemplates); err != nil {
		manager.Close()
		return nil, err
	}
	manager.SetRules(MigrateBackupOutcomeRules(config.NotificationRules))
	return manager, nil
}
