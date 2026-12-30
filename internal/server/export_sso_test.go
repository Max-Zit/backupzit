package server

import (
	"net/url"

	"golang.org/x/oauth2"
)

var SAMLAccounts = samlAccounts

// SSOConfirmQuery is what a confirmation asks the provider for.
func SSOConfirmQuery(c SSOSettings, claimsParameter bool) url.Values {
	oc := oauth2.Config{ClientID: "x"}
	u, _ := url.Parse(oc.AuthCodeURL("s", c.confirmOptions(claimsParameter)...))
	return u.Query()
}
