package skycmd

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/url"

	"github.com/concourse/dex/connector"
	"github.com/concourse/dex/connector/oidc"
	"github.com/concourse/flag/v2"
	"github.com/hashicorp/go-multierror"
)

func init() {
	RegisterConnector(&Connector{
		id:         "oidc",
		config:     &OIDCFlags{},
		teamConfig: &OIDCTeamFlags{},
	})
}

type OIDCFlags struct {
	DisplayName               string      `long:"display-name" description:"The auth provider name displayed to users on the login page"`
	Issuer                    string      `long:"issuer" description:"(Required) An OIDC issuer URL that will be used to discover provider configuration using the .well-known/openid-configuration"`
	ClientID                  string      `long:"client-id" description:"(Required) Client id"`
	ClientSecret              string      `long:"client-secret" description:"(Required) Client secret"`
	Scopes                    []string    `long:"scope" description:"Any additional scopes of [openid] that need to be requested during authorization. Default to [openid, profile, email]."`
	GroupsKey                 string      `long:"groups-key" default:"groups" description:"The groups key indicates which claim to use to map external groups to Concourse teams."`
	UserNameKey               string      `long:"user-name-key" default:"username" description:"The user name key indicates which claim to use to map an external user name to a Concourse user name."`
	CACerts                   []flag.File `long:"ca-cert" description:"CA Certificate"`
	InsecureSkipVerify        bool        `long:"skip-ssl-validation" description:"Skip SSL validation"`
	DisableGroups             bool        `long:"disable-groups" description:"Disable OIDC groups claims"`
	InsecureSkipEmailVerified bool        `long:"skip-email-verified-validation" description:"Ignore the email_verified claim from the upstream provider, treating all users as if email_verified were true."`
	DisableGetUserInfo        bool        `long:"disable-get-user-info" description:"When disabled, the OpenID Connector will not query the UserInfo endpoint for additional claims, e.g. groups"`
	OverrideClaimMapping      bool        `long:"override-claim-mapping" description:"Read groups and the user name from the claims --oidc-groups-key and --oidc-user-name-key name even when the token also carries the standard 'groups' or 'preferred_username' claim. Without it a standard claim, when present, wins over the configured key."`
	PromptType                string      `long:"prompt-type" default:"consent" description:"The 'prompt' parameter sent to the provider when a login asks for a renewable session, e.g. consent, login, select_account. 'omit' sends no prompt parameter, leaving the choice to the provider."`
}

// OIDCPromptOmit is the --oidc-prompt-type value that sends no prompt
// parameter. It is not a prompt value itself: 'none' is, and means something
// else.
const OIDCPromptOmit = "omit"

func (flag *OIDCFlags) Name() string {
	if flag.DisplayName != "" {
		return flag.DisplayName
	}
	return "OIDC"
}

func (flag *OIDCFlags) Validate() error {
	var errs *multierror.Error

	if flag.Issuer == "" {
		errs = multierror.Append(errs, errors.New("Missing issuer"))
	}

	if flag.ClientID == "" {
		errs = multierror.Append(errs, errors.New("Missing client-id"))
	}

	if flag.ClientSecret == "" {
		errs = multierror.Append(errs, errors.New("Missing client-secret"))
	}

	return errs.ErrorOrNil()
}

func (flag *OIDCFlags) Serialize(redirectURI string) ([]byte, error) {
	if err := flag.Validate(); err != nil {
		return nil, err
	}

	caCerts := []string{}
	for _, file := range flag.CACerts {
		caCerts = append(caCerts, file.Path())
	}

	config := oidc.Config{
		Issuer:                    flag.Issuer,
		ClientID:                  flag.ClientID,
		ClientSecret:              flag.ClientSecret,
		Scopes:                    flag.Scopes,
		UserNameKey:               flag.UserNameKey,
		RootCAs:                   caCerts,
		InsecureSkipVerify:        flag.InsecureSkipVerify,
		RedirectURI:               redirectURI,
		InsecureEnableGroups:      !flag.DisableGroups,
		InsecureSkipEmailVerified: flag.InsecureSkipEmailVerified,
		GetUserInfo:               !flag.DisableGetUserInfo,
		OverrideClaimMapping:      flag.OverrideClaimMapping,
	}

	config.ClaimMapping.GroupsKey = flag.GroupsKey
	config.ClaimMapping.PreferredUsernameKey = flag.UserNameKey

	// Unset leaves Dex's own default, which is consent.
	switch flag.PromptType {
	case "":
	case OIDCPromptOmit:
		return json.Marshal(OIDCConnectorConfig{Config: config, OmitPrompt: true})
	default:
		config.PromptType = &flag.PromptType
	}

	return json.Marshal(OIDCConnectorConfig{Config: config})
}

// OIDCConnectorConfig is the oidc connector's stored configuration: Dex's
// own, and whether to send no prompt parameter at all. Dex always sends one
// with a login that asks for a renewable session, so omitting it is done
// here, on the login URL Dex's connector builds. The Dex server opens the
// oidc connector through this type.
type OIDCConnectorConfig struct {
	oidc.Config
	OmitPrompt bool `json:"omitPrompt,omitempty"`
}

func (c *OIDCConnectorConfig) Open(id string, logger *slog.Logger) (connector.Connector, error) {
	conn, err := c.Config.Open(id, logger)
	if err != nil {
		return nil, err
	}

	// Overage is of the standard groups claim, so it matters only to a
	// connector that reads groups from it.
	groupsKey := c.ClaimMapping.GroupsKey
	if c.InsecureEnableGroups && (groupsKey == "" || groupsKey == "groups") && !guardOIDCGroupOverage(conn) {
		logger.Warn("the oidc connector's token requests could not be watched for group overage; a user in too many groups will log in without them")
	}

	if !c.OmitPrompt {
		return conn, nil
	}

	callback, isCallback := conn.(connector.CallbackConnector)
	refresh, isRefresh := conn.(connector.RefreshConnector)
	tokenIdentity, isTokenIdentity := conn.(connector.TokenIdentityConnector)
	if !isCallback || !isRefresh || !isTokenIdentity {
		return nil, errors.New("the oidc connector no longer offers login, refresh and token identity; --oidc-prompt-type=omit must wrap all it offers")
	}

	return &promptlessOIDCConnector{
		CallbackConnector:      callback,
		RefreshConnector:       refresh,
		TokenIdentityConnector: tokenIdentity,
	}, nil
}

// promptlessOIDCConnector is Dex's oidc connector with the prompt parameter
// taken off its login URL.
type promptlessOIDCConnector struct {
	connector.CallbackConnector
	connector.RefreshConnector
	connector.TokenIdentityConnector
}

func (c *promptlessOIDCConnector) LoginURL(s connector.Scopes, callbackURL, state string) (string, error) {
	loginURL, err := c.CallbackConnector.LoginURL(s, callbackURL, state)
	if err != nil {
		return "", err
	}

	u, err := url.Parse(loginURL)
	if err != nil {
		return "", err
	}
	query := u.Query()
	query.Del("prompt")
	u.RawQuery = query.Encode()
	return u.String(), nil
}

func (c *promptlessOIDCConnector) Close() error {
	if closer, ok := c.CallbackConnector.(io.Closer); ok {
		return closer.Close()
	}
	return nil
}

type OIDCTeamFlags struct {
	Users  []string `json:"users" long:"user" description:"A whitelisted OIDC user" value-name:"USERNAME"`
	Groups []string `json:"groups" long:"group" description:"A whitelisted OIDC group" value-name:"GROUP_NAME"`
}

func (flag *OIDCTeamFlags) GetUsers() []string {
	return flag.Users
}

func (flag *OIDCTeamFlags) GetGroups() []string {
	return flag.Groups
}
