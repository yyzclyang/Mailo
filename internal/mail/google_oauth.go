package mail

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"mailo/internal/netx"
)

const googleScope = "https://mail.google.com/ openid email"

type googleDesktopClient struct {
	ID     string
	Secret string
}

// 构建时通过临时源码注入，未配置时仍可使用应用专用密码。
var googleClient googleDesktopClient

func GoogleOAuthAvailable() bool {
	return googleClient.ID != "" && googleClient.Secret != ""
}

func GoogleOAuthConfig() (OAuthConfig, error) {
	return googleClient.config()
}

func (g googleDesktopClient) config() (OAuthConfig, error) {
	g.ID, g.Secret = strings.TrimSpace(g.ID), strings.TrimSpace(g.Secret)
	if g.ID == "" || g.Secret == "" {
		return OAuthConfig{}, errors.New("当前版本未配置 Google 登录，请使用应用专用密码或安装已配置的版本")
	}
	return OAuthConfig{
		AuthorizeURL: "https://accounts.google.com/o/oauth2/v2/auth",
		TokenURL:     "https://oauth2.googleapis.com/token",
		userInfoURL:  "https://openidconnect.googleapis.com/v1/userinfo",
		Scope:        googleScope,
		google:       &g,
	}, nil
}

// 登录提示无法限制浏览器中的账号选择，必须核对授权对应的邮箱。
func (c OAuthConfig) verifyGoogleEmail(ctx context.Context, client *http.Client, token, email string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.userInfoURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(req)
	if err != nil {
		return oauthNetworkError(ctx, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == 401 || resp.StatusCode == 403 {
		return &netx.StageError{Stage: netx.StageAuth, Message: "无法核对 Google 账户，请授予邮箱地址访问权限"}
	}
	if resp.StatusCode != http.StatusOK {
		return oauthNetworkError(ctx, nil)
	}
	var info struct {
		Email    string `json:"email"`
		Verified bool   `json:"email_verified"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64*1024)).Decode(&info); err != nil {
		return oauthNetworkError(ctx, err)
	}
	if !info.Verified || email == "" || !sameGoogleEmail(info.Email, email) {
		return &netx.StageError{Stage: netx.StageAuth, Message: "请使用与所填邮箱地址一致的已验证 Google 账号登录"}
	}
	return nil
}

// sameGoogleEmail 兼容 @googlemail.com 与 @gmail.com 等价别名。
func sameGoogleEmail(a, b string) bool {
	norm := func(s string) string {
		s = strings.ToLower(strings.TrimSpace(s))
		if before, ok := strings.CutSuffix(s, "@googlemail.com"); ok {
			return before + "@gmail.com"
		}
		return s
	}
	return norm(a) == norm(b)
}
