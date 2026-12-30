package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"mailo/internal/version"
)

const (
	appName         = "Mailo"
	bundleID        = "io.github.yyzclyang.mailo"
	binDir          = "dist"
	defaultMinMacOS = "13.0"
	iconSourcePath  = "assets/images/mailo.png"
)

var (
	googleCredRe     = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	versionRe        = regexp.MustCompile(`^[0-9]+(\.[0-9]+){0,2}$`)
	signIdentityHint = []string{"Mailo Local Dev", "Apple Development", "Developer ID Application"}
)

type config struct {
	version      string
	minMacOS     string
	signIdentity string
	dmgSuffix    string
}

// 统一编排 Mailo 的编译、打包、校验与 DMG 生成流程。
func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	err := run(ctx, os.Args[1:])
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	if len(args) != 1 {
		return errors.New("用法：go run ./cmd/build <build|app|verify-bundle|dmg>")
	}
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	switch args[0] {
	case "build":
		return runBuild(ctx, cfg)
	case "app":
		return runApp(ctx, cfg)
	case "verify-bundle":
		return runVerifyBundle(ctx, cfg)
	case "dmg":
		return runDMG(ctx, cfg)
	default:
		return fmt.Errorf("未知命令：%s", args[0])
	}
}

func loadConfig() (config, error) {
	ver := strings.TrimSpace(os.Getenv("APP_VERSION"))
	if ver == "" {
		ver = version.Current
	}
	if err := validateVersion(ver); err != nil {
		return config{}, err
	}
	minOS := strings.TrimSpace(os.Getenv("MIN_MACOS_VERSION"))
	if minOS == "" {
		minOS = defaultMinMacOS
	}
	return config{
		version:      ver,
		minMacOS:     minOS,
		signIdentity: strings.TrimSpace(os.Getenv("SIGN_IDENTITY")),
		dmgSuffix:    strings.TrimSpace(os.Getenv("DMG_SUFFIX")),
	}, nil
}

func validateVersion(v string) error {
	if !versionRe.MatchString(v) {
		return fmt.Errorf("无效的应用版本 %q：必须为一至三段数字（如 0.2.2）", v)
	}
	return nil
}

func appBundlePath() string {
	return filepath.Join(binDir, appName+".app")
}

func runBuild(ctx context.Context, cfg config) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		return err
	}
	id, secret, err := resolveGoogleCreds(
		os.Getenv("GOOGLE_CLIENT_ID"),
		os.Getenv("GOOGLE_CLIENT_SECRET"),
		os.Getenv("GITHUB_ACTIONS"),
		os.Getenv("GITHUB_EVENT_NAME"),
		".env",
	)
	if err != nil {
		return err
	}

	args := []string{"build"}
	if id == "" && secret == "" {
		fmt.Println("未配置 Google 登录，Gmail 仅支持应用专用密码。")
	} else {
		cwd, err := os.Getwd()
		if err != nil {
			return err
		}
		tmpDir, err := os.MkdirTemp("", "mailo-build-*")
		if err != nil {
			return err
		}
		defer os.RemoveAll(tmpDir)

		overlayPath, err := writeGoogleOverlay(tmpDir, cwd, id, secret)
		if err != nil {
			return err
		}
		args = append(args, "-overlay="+overlayPath)
	}

	args = append(args,
		"-ldflags", fmt.Sprintf("-X mailo/internal/version.Current=%s", cfg.version),
		"-o", filepath.Join(binDir, "mailo"),
		"./cmd/mailo",
	)
	return runCmd(ctx, buildEnv(os.Environ(), cfg.minMacOS), "go", args...)
}

// 仅在本地非 CI 环境读取 .env 中两个指定字段，避免执行脚本或混用不同来源凭据。
func resolveGoogleCreds(envID, envSecret, ghActions, ghEvent, dotenvPath string) (string, string, error) {
	id, secret := envID, envSecret
	if id == "" && secret == "" && ghActions == "" {
		f, err := os.Open(dotenvPath)
		if err == nil {
			defer f.Close()
			id, secret, err = parseDotenvGoogleCreds(f)
			if err != nil {
				return "", "", fmt.Errorf("读取 %s 失败: %w", dotenvPath, err)
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", "", fmt.Errorf("读取 %s 失败: %w", dotenvPath, err)
		}
	}
	if id == "" && secret == "" && ghEvent != "push" {
		return "", "", nil
	}
	if !googleCredRe.MatchString(id) || !googleCredRe.MatchString(secret) {
		return "", "", errors.New("请检查 GOOGLE_CLIENT_ID 和 GOOGLE_CLIENT_SECRET，两个字段必须同时配置且不带引号。")
	}
	return id, secret, nil
}

func parseDotenvGoogleCreds(r io.Reader) (string, string, error) {
	var id, secret string
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		line := strings.TrimSuffix(sc.Text(), "\r")
		if v, ok := strings.CutPrefix(line, "GOOGLE_CLIENT_ID="); ok {
			id = v
		} else if v, ok := strings.CutPrefix(line, "GOOGLE_CLIENT_SECRET="); ok {
			secret = v
		}
	}
	if err := sc.Err(); err != nil {
		return "", "", err
	}
	return id, secret, nil
}

// 生成临时 overlay 文件，避免凭据出现在命令行参数和构建日志中。
func writeGoogleOverlay(tmpDir, cwd, id, secret string) (string, error) {
	srcPath := filepath.Join(tmpDir, "google.go")
	src := fmt.Sprintf("package mail\nfunc init() { googleClient = googleDesktopClient{ID: %q, Secret: %q} }\n", id, secret)
	if err := os.WriteFile(srcPath, []byte(src), 0o600); err != nil {
		return "", err
	}
	overlay := struct {
		Replace map[string]string `json:"Replace"`
	}{
		Replace: map[string]string{
			filepath.Join(cwd, "internal/mail/google_client_generated.go"): srcPath,
		},
	}
	data, err := json.Marshal(overlay)
	if err != nil {
		return "", err
	}
	overlayPath := filepath.Join(tmpDir, "overlay.json")
	if err := os.WriteFile(overlayPath, data, 0o600); err != nil {
		return "", err
	}
	return overlayPath, nil
}

// 组装 macOS 最低版本与 CGO 标志，并移除传入子进程的 Google 凭据环境变量。
func buildEnv(base []string, minMacOS string) []string {
	var cgoCFlags, cgoLDFlags string
	env := make([]string, 0, len(base)+3)
	for _, kv := range base {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		switch k {
		case "GOOGLE_CLIENT_ID", "GOOGLE_CLIENT_SECRET", "MACOSX_DEPLOYMENT_TARGET":
			continue
		case "CGO_CFLAGS":
			cgoCFlags = strings.TrimSpace(v)
			continue
		case "CGO_LDFLAGS":
			cgoLDFlags = strings.TrimSpace(v)
			continue
		}
		env = append(env, kv)
	}
	if cgoCFlags == "" {
		cgoCFlags = "-O2 -g"
	}
	if cgoLDFlags == "" {
		cgoLDFlags = "-O2 -g"
	}
	minFlag := "-mmacosx-version-min=" + minMacOS
	env = append(env,
		"MACOSX_DEPLOYMENT_TARGET="+minMacOS,
		"CGO_CFLAGS="+cgoCFlags+" "+minFlag,
		"CGO_LDFLAGS="+cgoLDFlags+" "+minFlag,
	)
	return env
}

func runApp(ctx context.Context, cfg config) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	bundle := appBundlePath()
	if err := os.RemoveAll(bundle); err != nil {
		return err
	}
	macOSDir := filepath.Join(bundle, "Contents", "MacOS")
	resDir := filepath.Join(bundle, "Contents", "Resources")
	if err := os.MkdirAll(macOSDir, 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(resDir, 0o755); err != nil {
		return err
	}
	if err := copyFile(filepath.Join(binDir, "mailo"), filepath.Join(macOSDir, appName), 0o755); err != nil {
		return err
	}
	if err := generateICNS(iconSourcePath, filepath.Join(resDir, "AppIcon.icns")); err != nil {
		return err
	}
	plist, err := renderInfoPlist(cfg)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(bundle, "Contents", "Info.plist"), plist, 0o644); err != nil {
		return err
	}
	sign := resolveSignIdentity(ctx, cfg.signIdentity)
	return runCmd(ctx, nil, "codesign", "--force", "--deep", "--sign", sign, bundle)
}

func renderInfoPlist(cfg config) ([]byte, error) {
	esc := func(s string) (string, error) {
		var b bytes.Buffer
		if err := xml.EscapeText(&b, []byte(s)); err != nil {
			return "", err
		}
		return b.String(), nil
	}
	ver, err := esc(cfg.version)
	if err != nil {
		return nil, err
	}
	minOS, err := esc(cfg.minMacOS)
	if err != nil {
		return nil, err
	}
	content := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>CFBundleName</key><string>%s</string>
  <key>CFBundleDisplayName</key><string>%s</string>
  <key>CFBundleIdentifier</key><string>%s</string>
  <key>CFBundleExecutable</key><string>%s</string>
  <key>CFBundleIconFile</key><string>AppIcon</string>
  <key>CFBundlePackageType</key><string>APPL</string>
  <key>CFBundleVersion</key><string>%s</string>
  <key>CFBundleShortVersionString</key><string>%s</string>
  <key>NSHighResolutionCapable</key><true/>
  <key>LSMinimumSystemVersion</key><string>%s</string>
</dict>
</plist>
`, appName, appName, bundleID, appName, ver, ver, minOS)
	return []byte(content), nil
}

// 优先复用持久本地代码签名身份，避免重编后钥匙串重复弹窗；不可用时回退临时签名。
func resolveSignIdentity(ctx context.Context, override string) string {
	if override != "" {
		return override
	}
	out, err := cmdOutput(ctx, "security", "find-identity", "-v", "-p", "codesigning")
	if err != nil {
		return "-"
	}
	if id := parseSignIdentity(out); id != "" {
		return id
	}
	return "-"
}

func parseSignIdentity(out string) string {
	for _, line := range strings.Split(out, "\n") {
		matched := false
		for _, hint := range signIdentityHint {
			if strings.Contains(line, hint) {
				matched = true
				break
			}
		}
		if !matched {
			continue
		}
		parts := strings.Split(line, `"`)
		if len(parts) >= 2 && strings.TrimSpace(parts[1]) != "" {
			return parts[1]
		}
	}
	return ""
}

func runVerifyBundle(ctx context.Context, cfg config) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	bundle := appBundlePath()
	binPath := filepath.Join(bundle, "Contents", "MacOS", appName)
	plistPath := filepath.Join(bundle, "Contents", "Info.plist")
	required := []string{
		binPath,
		filepath.Join(bundle, "Contents", "Resources", "AppIcon.icns"),
		plistPath,
	}
	for _, p := range required {
		info, err := os.Stat(p)
		if err != nil || info.IsDir() {
			return fmt.Errorf("应用包缺少文件：%s", p)
		}
	}
	if err := runCmd(ctx, nil, "codesign", "--verify", "--deep", "--strict", bundle); err != nil {
		return err
	}
	if err := runCmd(ctx, nil, "plutil", "-lint", plistPath); err != nil {
		return err
	}

	plistChecks := []struct {
		key  string
		want string
	}{
		{"CFBundleVersion", cfg.version},
		{"CFBundleShortVersionString", cfg.version},
		{"LSMinimumSystemVersion", cfg.minMacOS},
	}
	for _, check := range plistChecks {
		got, err := cmdOutput(ctx, "plutil", "-extract", check.key, "raw", "-o", "-", plistPath)
		if err != nil {
			return err
		}
		if got != check.want {
			return fmt.Errorf("Info.plist %s (%s) 与预期 (%s) 不一致", check.key, got, check.want)
		}
	}

	loadCmds, err := cmdOutput(ctx, "otool", "-l", binPath)
	if err != nil {
		return err
	}
	minosList := parseOtoolMinOS(loadCmds)
	if len(minosList) == 0 {
		return fmt.Errorf("无法从 %s 读取 Mach-O LC_BUILD_VERSION minos", binPath)
	}
	for _, actual := range minosList {
		if actual != cfg.minMacOS {
			return fmt.Errorf("可执行文件最低系统版本 (%s) 与预期 (%s) 不一致", actual, cfg.minMacOS)
		}
	}

	leaked, err := findSensitiveFiles(bundle)
	if err != nil {
		return err
	}
	if len(leaked) > 0 {
		return fmt.Errorf("应用包存在敏感文件残留：%s", strings.Join(leaked, ", "))
	}
	fmt.Printf("Bundle verified clean: %s\n", bundle)
	return nil
}

func parseOtoolMinOS(out string) []string {
	var res []string
	inBV := false
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		if fields[0] == "cmd" {
			inBV = fields[1] == "LC_BUILD_VERSION"
		} else if inBV && fields[0] == "minos" {
			res = append(res, fields[1])
		}
	}
	return res
}

func findSensitiveFiles(root string) ([]string, error) {
	var leaked []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if isSensitiveFile(d.Name()) {
			leaked = append(leaked, path)
		}
		return nil
	})
	return leaked, err
}

func isSensitiveFile(name string) bool {
	if strings.Contains(name, ".sqlite") {
		return true
	}
	switch filepath.Ext(name) {
	case ".db", ".json", ".env", ".key", ".pem", ".log":
		return true
	}
	return false
}

func runDMG(ctx context.Context, cfg config) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	suffix := cfg.dmgSuffix
	if suffix == "" {
		rev, err := cmdOutput(ctx, "git", "rev-parse", "--verify", "HEAD")
		if err != nil {
			return err
		}
		if len(rev) < 6 {
			return fmt.Errorf("无效的提交哈希：%s", rev)
		}
		suffix = rev[:6]
	}
	dmgPath := filepath.Join(binDir, fmt.Sprintf("%s-%s.dmg", appName, suffix))

	tmpDir, err := os.MkdirTemp(binDir, "dmg.*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	volDir := filepath.Join(tmpDir, "volume")
	if err := os.Mkdir(volDir, 0o755); err != nil {
		return err
	}
	if err := runCmd(ctx, nil, "ditto", appBundlePath(), filepath.Join(volDir, appName+".app")); err != nil {
		return err
	}
	if err := os.Symlink("/Applications", filepath.Join(volDir, "Applications")); err != nil {
		return err
	}
	tmpDMG := filepath.Join(tmpDir, "image.dmg")
	if err := runCmd(ctx, nil, "hdiutil", "create", "-volname", appName, "-srcfolder", volDir, "-format", "UDZO", tmpDMG); err != nil {
		return err
	}
	if err := runCmd(ctx, nil, "hdiutil", "verify", tmpDMG); err != nil {
		return err
	}
	if err := os.Rename(tmpDMG, dmgPath); err != nil {
		return err
	}
	fmt.Printf("已生成 %s\n", dmgPath)
	return nil
}

func copyFile(src, dst string, mode fs.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

func newCommand(ctx context.Context, env []string, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Cancel = func() error {
		return cmd.Process.Signal(syscall.SIGTERM)
	}
	cmd.WaitDelay = 5 * time.Second
	if env != nil {
		cmd.Env = env
	}
	return cmd
}

func runCmd(ctx context.Context, env []string, name string, args ...string) error {
	cmd := newCommand(ctx, env, name, args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func cmdOutput(ctx context.Context, name string, args ...string) (string, error) {
	var stdout, stderr bytes.Buffer
	cmd := newCommand(ctx, nil, name, args...)
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return "", fmt.Errorf("%s 失败: %w: %s", name, err, msg)
		}
		return "", fmt.Errorf("%s 失败: %w", name, err)
	}
	return strings.TrimSpace(stdout.String()), nil
}
