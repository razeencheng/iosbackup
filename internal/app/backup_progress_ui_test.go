package app

import (
	"strings"
	"testing"
)

func TestBackupProgressRecommendedMarkupContract(t *testing.T) {
	markup := readEmbeddedPage(t, "index.html")
	for _, want := range []string{
		`.backup-progress-panel{`,
		`.backup-overall-track{`,
		`.backup-current-file{`,
		`role="progressbar"`,
		`aria-valuemin="0"`,
		`aria-valuemax="100"`,
		`id="bkprogress-current-{{$d.UDID}}" class="backup-current-file hidden"`,
		`@media(prefers-reduced-motion:reduce)`,
	} {
		if !strings.Contains(markup, want) {
			t.Errorf("正式页面缺少推荐进度组件约束 %q", want)
		}
	}
	if strings.Contains(markup, "文件切换时这里会从零重新计算") {
		t.Fatal("正式页面不应使用容易误解的旧说明")
	}
	if strings.Contains(markup, `class="backup-file-track"`) {
		t.Fatal("推荐版只应保留一条总体进度条，当前文件使用次级文字")
	}
}

func TestBackupProgressRendererCoversApprovedStateMatrix(t *testing.T) {
	indexMarkup := readEmbeddedPage(t, "index.html")
	onboardingMarkup := readEmbeddedPage(t, "onboarding.html")
	sharedScriptBytes, err := templateFS.ReadFile("static/backup-progress.js")
	if err != nil {
		t.Fatalf("读取共享进度模块失败: %v", err)
	}
	sharedScript := string(sharedScriptBytes)
	onboardingScriptBytes, err := templateFS.ReadFile("static/onboarding.js")
	if err != nil {
		t.Fatalf("读取向导脚本失败: %v", err)
	}
	onboardingScript := string(onboardingScriptBytes)

	for _, mode := range []string{
		`return 'preparing'`,
		`return 'transferring'`,
		`return 'overall-only'`,
		`return 'reconnecting'`,
		`return 'interrupted'`,
		`return 'completed'`,
		`return 'failed'`,
	} {
		if !strings.Contains(sharedScript, mode) {
			t.Errorf("共享进度模块缺少状态模式 %q", mode)
		}
	}
	for _, behavior := range []string{
		`function mode(progress)`,
		`function formatBytes(value)`,
		`function formatCurrentFile(progress)`,
		`function formatActivity(progress)`,
		`function resolve(device, progress, tracker)`,
	} {
		if !strings.Contains(sharedScript, behavior) {
			t.Errorf("共享进度模块缺少行为 %q", behavior)
		}
	}
	for page, markup := range map[string]string{
		"index.html":      indexMarkup,
		"onboarding.html": onboardingMarkup,
	} {
		if !strings.Contains(markup, `/static/backup-progress.js?v={{.Version}}`) {
			t.Errorf("%s 应加载共享进度脚本 /static/backup-progress.js", page)
		}
	}
	for _, behavior := range []string{
		`function renderBackupProgress(d)`,
		`IOSBKBackupProgress.resolve(d,progress,panel)`,
	} {
		if !strings.Contains(indexMarkup, behavior) {
			t.Errorf("主控台进度渲染器缺少行为 %q", behavior)
		}
	}
	if !strings.Contains(onboardingScript, `helper.resolve(device, progress, tracker)`) {
		t.Errorf("向导进度渲染器应复用共享 IOSBKBackupProgress.resolve")
	}
}

func TestBackupProgressCopyIsBilingualAndActionable(t *testing.T) {
	catalog := uiMessageCatalog(t)
	for _, key := range []string{"progress.currentFile", "progress.currentFileHint", "progress.separator", "progress.reconnectingTitle", "progress.interruptedHint", "progress.storageHint", "progress.localFailedHint", "progress.localCancelledHint"} {
		for _, locale := range []string{"en", "zh-CN"} {
			if catalog[locale][key] == "" {
				t.Errorf("missing progress translation %s: %s", locale, key)
			}
		}
	}
	if !strings.Contains(catalog["en"]["progress.storageHint"], "free space") || !strings.Contains(catalog["zh-CN"]["progress.storageHint"], "写入权限") {
		t.Fatal("storage failure needs actionable guidance")
	}
}

func TestBackupProgressServerFallbackShowsPreparingWithoutFakeBytes(t *testing.T) {
	dev := &device{UDID: "U-PROGRESS-UI", Name: "很长的设备名称 iPhone for Family Backup", DeviceType: "iPhone", IsOnline: true, Connection: connectionTypeDesc(connectTypeNetwork)}
	cfg := &backupConfig{UDID: dev.UDID, BackupDirectory: "/backups"}
	markup := renderIndex(t, homePayload{
		Devices:        []*device{dev},
		Configs:        map[string]*backupConfig{dev.UDID: cfg},
		BackupStatuses: map[string]bool{dev.UDID: true},
	})

	if !strings.Contains(markup, `id="bkbar-U-PROGRESS-UI" class="backup-progress-panel"`) {
		t.Fatal("服务端初始渲染应在任务运行时显示准备状态")
	}
	if strings.Contains(markup, "209 MB") || strings.Contains(markup, "440 MB") {
		t.Fatal("没有真实 SSE 数据时不能伪造当前文件字节")
	}
	if !strings.Contains(markup, `class="device-name"`) {
		t.Fatal("长设备名应使用可收缩、截断的语义样式")
	}
}
