package app

import (
	"io/fs"
	"sort"
	"strings"
	"testing"
)

func stripCSSComments(source string) string {
	var out strings.Builder
	out.Grow(len(source))
	for i := 0; i < len(source); {
		if i+1 < len(source) && source[i] == '/' && source[i+1] == '*' {
			end := strings.Index(source[i+2:], "*/")
			if end < 0 {
				break
			}
			i += 2 + end + 2
			continue
		}
		out.WriteByte(source[i])
		i++
	}
	return out.String()
}

func extractReducedMotionBlocks(source string) []string {
	const needle = "@media(prefers-reduced-motion:reduce){"
	var blocks []string
	offset := 0
	for {
		idx := strings.Index(source[offset:], needle)
		if idx < 0 {
			break
		}
		start := offset + idx + len(needle)
		depth := 1
		pos := start
		for pos < len(source) && depth > 0 {
			switch source[pos] {
			case '{':
				depth++
			case '}':
				depth--
			}
			pos++
		}
		if depth == 0 {
			blocks = append(blocks, source[start:pos-1])
		}
		offset = pos
	}
	return blocks
}

// 动效必须自带减弱动效分支：任何声明动画或过渡的页面与样式表，
// 都要带上 prefers-reduced-motion 处理，且需实际缩短或关闭动画、终止无限循环，
// 并单独覆盖 ::backdrop（避免旧浏览器因混合选择器而整条丢弃通用规则）。
func TestAnimatedAssetsRespectReducedMotion(t *testing.T) {
	var files []string
	for _, dir := range []struct {
		path   string
		suffix string
	}{
		{path: "templates", suffix: ".html"},
		{path: "static", suffix: ".css"},
	} {
		entries, err := fs.ReadDir(templateFS, dir.path)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			if !entry.IsDir() && strings.HasSuffix(entry.Name(), dir.suffix) {
				files = append(files, dir.path+"/"+entry.Name())
			}
		}
	}
	sort.Strings(files)

	motionProps := []string{
		"animation:",
		"animation-name:",
		"transition:",
		"transition-property:",
		"transition-duration:",
	}

	const globalReset = "*,*::before,*::after{animation-duration:.001ms!important;animation-iteration-count:1!important;transition-duration:.001ms!important}"

	checked := 0
	for _, name := range files {
		data, err := templateFS.ReadFile(name)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		source := stripCSSComments(string(data))
		hasMotion := false
		for _, prop := range motionProps {
			if strings.Contains(source, prop) {
				hasMotion = true
				break
			}
		}
		if !hasMotion {
			continue
		}
		checked++
		blocks := extractReducedMotionBlocks(source)
		if len(blocks) == 0 {
			t.Errorf("%s 声明了动效但缺少 @media(prefers-reduced-motion:reduce) 分支", name)
			continue
		}
		joined := strings.Join(blocks, "\n")
		if name == "static/icons.css" {
			if !strings.Contains(joined, ".fa-spin{animation-duration:3s!important;animation-iteration-count:infinite!important}") {
				t.Errorf("%s 的减弱动效分支应保留低速 .fa-spin 提示并加 !important", name)
			}
			continue
		}
		if !strings.Contains(joined, globalReset) {
			t.Errorf("%s 的减弱动效分支缺少全局重置规则，可能漏掉页面中的其他动效选择器", name)
		}
		if strings.Contains(joined, "*,*::before,*::after,::backdrop") {
			t.Errorf("%s 不应将 ::backdrop 混入通用选择器列表，旧版浏览器会整条丢弃", name)
		}
		if strings.Contains(source, "::backdrop{animation:") && !strings.Contains(joined, "::backdrop{animation-duration:.001ms!important;animation-iteration-count:1!important;transition-duration:.001ms!important}") {
			t.Errorf("%s 为 ::backdrop 声明了动画但减弱动效分支未单独覆盖 ::backdrop", name)
		}
	}
	if checked == 0 {
		t.Fatal("没有扫描到任何动效声明，检查扫描路径是否正确")
	}
}

func TestTerminalBackupProgressKeepsColorTransition(t *testing.T) {
	markup := stripCSSComments(readEmbeddedPage(t, "index.html"))
	if strings.Contains(markup, `.backup-progress-panel[data-progress-terminal="true"] .backup-overall-fill{transition:none`) {
		t.Fatal("终态进度条规则不应设置 transition:none，否则完成/失败变色仍会硬跳")
	}
	if !strings.Contains(markup, `.backup-progress-panel[data-progress-terminal="true"] .backup-overall-fill{transition:background-color .3s linear`) {
		t.Fatal("终态进度条应保留 background-color 过渡以便完成/失败平滑变色")
	}
	if !strings.Contains(markup, `.backup-overall-track.indeterminate .backup-overall-fill{width:34%;background:var(--iosbk-progress-fill) linear-gradient(`) {
		t.Fatal("不确定进度条扫描渐变应保留不透明底色 var(--iosbk-progress-fill)，避免直接完成时先闪空再淡入")
	}
	if !strings.Contains(markup, `@media(prefers-reduced-motion:reduce){.backup-overall-fill{transition:none!important}`) {
		t.Fatal("减弱动效分支应使用 !important 覆盖进度条过渡")
	}
}
