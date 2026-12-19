package mail

import "errors"

const (
	DefaultMicrosoftAuthorizeURL = "https://login.microsoftonline.com/common/oauth2/v2.0/authorize"
	DefaultMicrosoftTokenURL     = "https://login.microsoftonline.com/common/oauth2/v2.0/token"
	DefaultMicrosoftRedirectBase = "http://localhost"
	MicrosoftIMAPScope           = "https://outlook.office.com/IMAP.AccessAsUser.All offline_access"
)

const microsoftClientID = "9c203206-e5a1-40d9-a4a7-2e6862a9c7a5"

var ErrMicrosoftAuthDeclined = errors.New("用户已拒绝微软授权")

type MicrosoftOAuthConfig = OAuthConfig
