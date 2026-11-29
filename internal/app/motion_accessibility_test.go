package app

import (
	"io/fs"
	"sort"
	"strings"
	"testing"
)

// 动效必须自带减弱动效分支：任何声明 animation/transition 的页面或样式表，
// 都要带上 prefers-reduced-motion 处理，否则前庭敏感用户无法关闭这些运动。
// 该约束同时防止后续新增动效时只写动画、忘记无障碍分支。
func TestAnimatedAssetsRespectReducedMotion(t *testing.T) {
	files := []string{
		"templates/index.html",
		"templates/login.html",
		"templates/notifications.html",
		"templates/onboarding.html",
	}
	entries, err := fs.ReadDir(templateFS, "static")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".css") {
			files = append(files, "static/"+entry.Name())
		}
	}
	sort.Strings(files)

	checked := 0
	for _, name := range files {
		data, err := templateFS.ReadFile(name)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		source := string(data)
		if !strings.Contains(source, "animation:") && !strings.Contains(source, "transition:") {
			continue
		}
		checked++
		if !strings.Contains(source, "prefers-reduced-motion") {
			t.Errorf("%s 声明了动效但缺少 prefers-reduced-motion 分支", name)
		}
	}
	if checked == 0 {
		t.Fatal("没有扫描到任何动效声明，检查扫描路径是否正确")
	}
}
