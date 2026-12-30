package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"mailo/internal/version"
)

func TestResolveGoogleCreds(t *testing.T) {
	dir := t.TempDir()
	dotenv := filepath.Join(dir, ".env")
	if err := os.WriteFile(dotenv, []byte("GOOGLE_CLIENT_ID=id_1.apps\r\nGOOGLE_CLIENT_SECRET=sec-2\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	id, sec, err := resolveGoogleCreds("", "", "", "", dotenv)
	if err != nil || id != "id_1.apps" || sec != "sec-2" {
		t.Fatalf("本地 .env 读取异常: id=%q sec=%q err=%v", id, sec, err)
	}

	// CI 环境下不读取本地 .env。
	id, sec, err = resolveGoogleCreds("", "", "true", "workflow_dispatch", dotenv)
	if err != nil || id != "" || sec != "" {
		t.Fatalf("CI 非 push 不应读取 .env: id=%q sec=%q err=%v", id, sec, err)
	}

	// push 发布缺少凭据必须报错。
	if _, _, err := resolveGoogleCreds("", "", "true", "push", dotenv); err == nil {
		t.Fatal("push 缺少凭据应返回错误")
	}

	// 只配置其中一个字段时不允许混用 .env。
	if _, _, err := resolveGoogleCreds("only_id", "", "", "", dotenv); err == nil {
		t.Fatal("只配置单个字段应返回错误")
	}

	// 带引号的非法字符必须拒绝。
	if _, _, err := resolveGoogleCreds(`"bad"`, "sec", "", "", dotenv); err == nil {
		t.Fatal("带引号凭据应返回错误")
	}

	// 超长行导致扫描失败时不应静默忽略。
	longEnv := filepath.Join(dir, "long.env")
	longContent := "PAD=" + strings.Repeat("a", 70*1024) + "\nGOOGLE_CLIENT_ID=id\nGOOGLE_CLIENT_SECRET=sec\n"
	if err := os.WriteFile(longEnv, []byte(longContent), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := resolveGoogleCreds("", "", "", "", longEnv); err == nil {
		t.Fatal("读取超长 .env 失败时应返回错误")
	}
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("read failed") }

func TestParseDotenvGoogleCredsError(t *testing.T) {
	if _, _, err := parseDotenvGoogleCreds(errReader{}); err == nil {
		t.Fatal("读取失败应返回错误")
	}
}

func TestCmdOutputIncludesStderr(t *testing.T) {
	_, err := cmdOutput(context.Background(), "sh", "-c", "echo boom-err >&2; exit 2")
	if err == nil || !strings.Contains(err.Error(), "boom-err") {
		t.Fatalf("应保留子命令 stderr，实际 err=%v", err)
	}
}

func TestWriteGoogleOverlay(t *testing.T) {
	tmp := t.TempDir()
	overlayPath, err := writeGoogleOverlay(tmp, "/repo", "cid", "csec")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(overlayPath)
	if err != nil {
		t.Fatal(err)
	}
	var parsed struct {
		Replace map[string]string `json:"Replace"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatal(err)
	}
	gotSrc := parsed.Replace["/repo/internal/mail/google_client_generated.go"]
	if gotSrc == "" {
		t.Fatalf("overlay 缺少目标映射: %s", string(raw))
	}
	src, err := os.ReadFile(gotSrc)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(src), `ID: "cid", Secret: "csec"`) {
		t.Fatalf("生成源码不符: %s", string(src))
	}
}

func TestBuildEnv(t *testing.T) {
	base := []string{
		"PATH=/usr/bin",
		"GOOGLE_CLIENT_ID=secret_id",
		"GOOGLE_CLIENT_SECRET=secret_val",
		"CGO_CFLAGS=-O3",
	}
	got := buildEnv(base, "14.0")
	for _, kv := range got {
		if strings.HasPrefix(kv, "GOOGLE_CLIENT_") {
			t.Fatalf("子进程环境不应包含凭据: %s", kv)
		}
	}
	want := []string{
		"PATH=/usr/bin",
		"MACOSX_DEPLOYMENT_TARGET=14.0",
		"CGO_CFLAGS=-O3 -mmacosx-version-min=14.0",
		"CGO_LDFLAGS=-O2 -g -mmacosx-version-min=14.0",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("buildEnv = %v, want %v", got, want)
	}
}

func TestParseSignIdentity(t *testing.T) {
	out := `
  1) AAAA "Some Other Cert"
  2) BBBB "Apple Development: Test (12345)"
  3) CCCC "Mailo Local Dev"
`
	if got := parseSignIdentity(out); got != "Apple Development: Test (12345)" {
		t.Fatalf("parseSignIdentity = %q", got)
	}
	if got := parseSignIdentity(`  1) AAAA "Unrelated"`); got != "" {
		t.Fatalf("无关证书应返回空: %q", got)
	}
}

func TestParseOtoolMinOS(t *testing.T) {
	sample := `
Load command 9
      cmd LC_BUILD_VERSION
  cmdsize 32
 platform 1
    minos 13.0
      sdk 15.2
Load command 10
      cmd LC_SOURCE_VERSION
    minos 99.0
`
	got := parseOtoolMinOS(sample)
	if !slices.Equal(got, []string{"13.0"}) {
		t.Fatalf("parseOtoolMinOS = %v, want [13.0]", got)
	}
}

func TestFindSensitiveFiles(t *testing.T) {
	dir := t.TempDir()
	files := []string{"Info.plist", "mail.db", "cache.sqlite-wal", "config.json", ".env", "a.key", "b.pem", "debug.log"}
	for _, f := range files {
		if err := os.WriteFile(filepath.Join(dir, f), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	leaked, err := findSensitiveFiles(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(leaked) != 7 {
		t.Fatalf("应检出 7 个敏感文件，实际 %d: %v", len(leaked), leaked)
	}
}

func TestGenerateICNS(t *testing.T) {
	dir := t.TempDir()
	srcPath := filepath.Join(dir, "in.png")
	outPath := filepath.Join(dir, "out", "AppIcon.icns")

	img := image.NewRGBA(image.Rect(0, 0, 32, 32))
	img.Set(0, 0, color.RGBA{R: 255, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(srcPath, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := generateICNS(srcPath, outPath); err != nil {
		t.Fatal(err)
	}
	icns, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(icns) < 8 || string(icns[:4]) != "icns" {
		t.Fatalf("生成的 icns 文件头异常: len=%d", len(icns))
	}
}

func TestValidateVersion(t *testing.T) {
	valid := []string{"1", "0.2", "0.2.2", "10.20.30"}
	for _, v := range valid {
		if err := validateVersion(v); err != nil {
			t.Errorf("合法版本 %q 不应报错: %v", v, err)
		}
	}

	invalid := []string{"", "v0.2.2", "0.2.2-beta.1", "0.2.2+build.1", "1.2.3.4", "0.2.", ".2.2", "0.a.2", "0.2.2 "}
	for _, v := range invalid {
		if err := validateVersion(v); err == nil {
			t.Errorf("非法版本 %q 应返回错误", v)
		}
	}
}

func TestLoadConfigVersion(t *testing.T) {
	t.Setenv("MIN_MACOS_VERSION", "")
	t.Setenv("SIGN_IDENTITY", "")
	t.Setenv("DMG_SUFFIX", "")

	t.Run("空白回退默认版本", func(t *testing.T) {
		for _, raw := range []string{"", "  \t "} {
			t.Setenv("APP_VERSION", raw)
			cfg, err := loadConfig()
			if err != nil {
				t.Fatalf("APP_VERSION=%q 不应报错: %v", raw, err)
			}
			if cfg.version != version.Current {
				t.Fatalf("APP_VERSION=%q 时，实际版本为 %q，预期为 %q", raw, cfg.version, version.Current)
			}
		}
	})

	t.Run("显式覆盖", func(t *testing.T) {
		t.Setenv("APP_VERSION", "1.2.3")
		cfg, err := loadConfig()
		if err != nil {
			t.Fatalf("显式覆盖不应报错: %v", err)
		}
		if cfg.version != "1.2.3" {
			t.Fatalf("覆盖后的版本为 %q，预期为 %q", cfg.version, "1.2.3")
		}
	})

	t.Run("去除首尾空白", func(t *testing.T) {
		t.Setenv("APP_VERSION", " \t 2.3.4 \n ")
		cfg, err := loadConfig()
		if err != nil {
			t.Fatalf("带首尾空白的合法版本不应报错: %v", err)
		}
		if cfg.version != "2.3.4" {
			t.Fatalf("去除首尾空白后的版本为 %q，预期为 %q", cfg.version, "2.3.4")
		}
	})

	t.Run("非法覆盖返回错误", func(t *testing.T) {
		for _, raw := range []string{"v1.2.3", "1.2.3-beta.1", "1.2.3.4"} {
			t.Setenv("APP_VERSION", raw)
			if _, err := loadConfig(); err == nil {
				t.Fatalf("非法 APP_VERSION=%q 应返回错误", raw)
			}
		}
	})
}
