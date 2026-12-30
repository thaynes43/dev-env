package session

import (
	"encoding/json"
	"net/url"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"

	"github.com/thaynes43/dev-env/web/portal"
)

type phonePasskeys struct {
	webauthn *webauthn.WebAuthn
	origin   string
}

type phoneUser struct {
	id          Handle
	setupName   string
	credentials []webauthn.Credential
}

func (u phoneUser) WebAuthnID() []byte                         { return u.id[:] }
func (u phoneUser) WebAuthnName() string                       { return u.setupName }
func (u phoneUser) WebAuthnDisplayName() string                { return u.setupName }
func (u phoneUser) WebAuthnCredentials() []webauthn.Credential { return u.credentials }

type phoneBinding struct {
	Session  Handle
	Phone    Handle
	AskID    string
	Digest   string
	Decision string
}

type phoneCeremony struct {
	Binding phoneBinding
	Session webauthn.SessionData
}

func newPhonePasskeys(origin *url.URL) (phonePasskeys, error) {
	wa, err := webauthn.New(&webauthn.Config{
		RPID: origin.Hostname(), RPDisplayName: "dev-env approvals",
		RPOrigins: []string{origin.String()}, RPTopOrigins: []string{origin.String()},
		AttestationPreference: protocol.PreferNoAttestation,
		AuthenticatorSelection: protocol.AuthenticatorSelection{
			ResidentKey: protocol.ResidentKeyRequirementRequired, UserVerification: protocol.VerificationRequired,
		},
		// The signed challenge is bounded by the store's clock in addition to
		// reporting the timeout to the browser.
		Timeouts: webauthn.TimeoutsConfig{
			Login:        webauthn.TimeoutConfig{Timeout: phoneChallengeTTL},
			Registration: webauthn.TimeoutConfig{Timeout: phoneChallengeTTL},
		},
	})
	if err != nil {
		return phonePasskeys{}, portal.ErrUnavailable
	}
	return phonePasskeys{wa, origin.String()}, nil
}

func (p phonePasskeys) register(id Handle, state webauthn.SessionData, raw []byte) (json.RawMessage, error) {
	parsed, err := protocol.ParseCredentialCreationResponseBytes(raw)
	if err != nil || !p.exactOrigin(parsed.Response.CollectedClientData) || state.UserVerification != protocol.VerificationRequired {
		return nil, portal.ErrDenied
	}
	credential, err := p.webauthn.CreateCredential(phoneUser{id: id}, state, parsed)
	if err != nil || !credential.Flags.UserVerified || (credential.Extensions.RK != nil && !*credential.Extensions.RK) {
		return nil, portal.ErrDenied
	}
	return marshalPhoneCredential(credential)
}

func storedPhoneUser(id Handle, raw json.RawMessage) (phoneUser, error) {
	var c webauthn.Credential
	if json.Unmarshal(raw, &c) != nil || len(c.ID) == 0 || len(c.PublicKey) == 0 || !c.Flags.UserVerified {
		return phoneUser{}, portal.ErrDenied
	}
	return phoneUser{id: id, credentials: []webauthn.Credential{c}}, nil
}

func (p phonePasskeys) assertion(raw []byte) (*protocol.ParsedCredentialAssertionData, error) {
	parsed, err := protocol.ParseCredentialRequestResponseBytes(raw)
	if err != nil || !p.exactOrigin(parsed.Response.CollectedClientData) {
		return nil, portal.ErrDenied
	}
	return parsed, nil
}

func (p phonePasskeys) verify(user phoneUser, state webauthn.SessionData, parsed *protocol.ParsedCredentialAssertionData, opening bool) (json.RawMessage, error) {
	if state.UserVerification != protocol.VerificationRequired {
		return nil, portal.ErrDenied
	}
	var credential *webauthn.Credential
	var err error
	if opening {
		_, credential, err = p.webauthn.ValidatePasskeyLogin(func(_, _ []byte) (webauthn.User, error) {
			return user, nil
		}, state, parsed)
	} else {
		credential, err = p.webauthn.ValidateLogin(user, state, parsed)
	}
	if err != nil || !credential.Flags.UserVerified || credential.Authenticator.CloneWarning {
		return nil, portal.ErrDenied
	}
	return marshalPhoneCredential(credential)
}

func (p phonePasskeys) exactOrigin(data protocol.CollectedClientData) bool {
	return data.Origin == p.origin && !data.CrossOrigin && data.TopOrigin == ""
}

func marshalPhoneCredential(credential *webauthn.Credential) (json.RawMessage, error) {
	// Keep the verified public credential and the library's counter/flag state.
	// The registration attestation is unnecessary for this RP's policy.
	credential.Attestation = webauthn.CredentialAttestation{}
	data, err := json.Marshal(credential)
	if err != nil {
		return nil, portal.ErrUnavailable
	}
	return data, nil
}
