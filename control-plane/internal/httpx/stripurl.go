package httpx

import (
	"errors"
	"net/url"
)

// StripURL strips the URL from a *url.Error. The http.Client error carries the whole URL, and
// several providers take the credential in it (api_key, key, client_secret, api_token, the
// user's passkey): without this cut, a network failure writes the credential to the log and to
// the message returned to the Portal (#98). Every request with a secret in the URL goes through here.
func StripURL(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}
