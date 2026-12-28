// SPDX-License-Identifier: Apache-2.0

package domain

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/asn1"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"net/netip"
	"regexp"
	"strings"
	"time"
)

// CASource says which authorities may have issued the certificate of an app.
type CASource string

// The sources. Internal is the CA that Starport has certificates signed by.
const (
	CASourceUnspecified CASource = ""
	CASourceSystem      CASource = "system"
	CASourceInternal    CASource = "internal"
)

// UpstreamTLS is the identity that an operator bound to a slot, for the hop from
// Pylon to the app. Without a ServerName the slot has none.
type UpstreamTLS struct {
	ServerName string   `json:"upstream_tls_server_name,omitempty"`
	CASource   CASource `json:"upstream_tls_ca_source,omitempty"`
	// IssuerProfile is what Nexus calls the way to Starport. Only and always with
	// CASourceInternal: there is no default for apps.
	IssuerProfile string `json:"upstream_tls_issuer_profile,omitempty"`
}

// Enrolls reports whether Starport has to get the app its certificate.
func (u UpstreamTLS) Enrolls() bool { return u.CASource == CASourceInternal }

var serverNameRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+$`)

// CheckServerName wants a full host name in lower case, as Pylon and Nexus do: no
// wildcard, address, underscore or trailing dot.
func CheckServerName(name string) error {
	_, err := netip.ParseAddr(name)
	if len(name) > 253 || !serverNameRE.MatchString(name) || err == nil || strings.Trim(name, "0123456789.") == "" {
		return fmt.Errorf("a server name that isn't a full DNS name in lower case is %w", ErrInvalid)
	}
	return nil
}

// CheckServerNameBelow also wants exactly one label below suffix.
func CheckServerNameBelow(name, suffix string) error {
	if err := CheckServerName(name); err != nil {
		return err
	}
	label, ok := strings.CutSuffix(name, "."+suffix)
	if suffix == "" || !ok || strings.Contains(label, ".") {
		return fmt.Errorf("a server name that isn't one label below the domain for apps is %w", ErrInvalid)
	}
	return nil
}

// Validate checks the identity by itself.
func (u UpstreamTLS) Validate() error {
	if u == (UpstreamTLS{}) {
		return nil
	}
	if err := CheckServerName(u.ServerName); err != nil {
		return err
	}
	switch {
	case u.CASource == CASourceInternal && opaqueRE.MatchString(u.IssuerProfile):
	case u.CASource == CASourceSystem && u.IssuerProfile == "":
	default:
		return fmt.Errorf("upstream TLS without a CA source, or whose issuer profile doesn't fit it, is %w", ErrInvalid)
	}
	return nil
}

// CheckUpstreamTLS checks that every server name of the document is one label below
// suffix.
func (o Operator) CheckUpstreamTLS(suffix string) error {
	for i, e := range o.Enrollments {
		for n, s := range e.IngressSlots {
			if s.ServerName == "" {
				continue
			}
			if err := CheckServerNameBelow(s.ServerName, suffix); err != nil {
				return invalid(fmt.Sprintf("enrollments[%d].ingress_slots[%d].upstream_tls_server_name", i, n), "%v", err)
			}
		}
	}
	return nil
}

// UpstreamStatus is the state of an enrollment, or of one signing for it.
type UpstreamStatus string

// The statuses. Retired is final. With an unknown outcome a certificate may have been
// issued, so no other is.
const (
	UpstreamPending UpstreamStatus = "pending"
	UpstreamIssued  UpstreamStatus = "issued"
	UpstreamRetired UpstreamStatus = "retired"
	UpstreamUnknown UpstreamStatus = "unknown_outcome"
)

// UpstreamEnrollment lets the VM of one front, of one generation, have certificates
// for the server name of its slot. The key is on a drive of its own, which only this
// VM ever gets.
type UpstreamEnrollment struct {
	ID             string
	PrincipalID    string // what Nexus calls the binding; it says nothing
	InstallationID InstallationID
	Slot           string
	Generation     int64
	Component      string
	Node           string
	WorkloadID     string // the VM
	DriveID        string // empty until it was made
	ServerName     string
	Profile        string
	Status         UpstreamStatus
	// TokenHash is that of the token that was made last. A token signs once.
	TokenHash string
	TokenUsed bool
	// Serial is that of the certificate that was issued last.
	Serial    string
	CreatedAt time.Time
	RetiredAt time.Time
	// Discarded: the drive is gone.
	Discarded bool
}

// UpstreamCertificate is an issued certificate. All of it is public.
type UpstreamCertificate struct {
	ChainPEM  string // the leaf and then the intermediates, never the root
	CAPEM     string
	Serial    string // lower-case hex
	SHA256    string // of the DER leaf
	NotBefore time.Time
	NotAfter  time.Time
}

// UpstreamIssue is one operation at the CA. It is recorded, with an unknown outcome,
// before the CA is asked.
type UpstreamIssue struct {
	OperationID  string
	EnrollmentID string
	// Replaces is the serial that is renewed, or empty for the first certificate.
	Replaces       string
	CSRFingerprint string
	CSR            string // PEM
	Status         UpstreamStatus
	Certificate    UpstreamCertificate // only if issued
	StartedAt      time.Time
}

// UpstreamRequest is what a node asks for. Node is who it says it is.
type UpstreamRequest struct {
	EnrollmentID, Node, PrincipalID, DriveID string
	CSR, CSRFingerprint                      string
	Token                                    Secret // of a first signing
	Renew                                    bool
	Serial                                   string // the current one, of a renewal
}

// HashToken returns what is kept of a token.
func HashToken(token Secret) string {
	if len(token.Bytes()) == 0 {
		return ""
	}
	sum := sha256.Sum256(token.Bytes())
	return hex.EncodeToString(sum[:])
}

func same(a, b string) bool { return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }

// Bound refuses a request that isn't for exactly this enrollment.
func (e UpstreamEnrollment) Bound(r UpstreamRequest, serverName string) error {
	if e.ID != r.EnrollmentID || e.DriveID == "" || e.Node != r.Node || e.PrincipalID != r.PrincipalID || e.DriveID != r.DriveID ||
		e.ServerName != serverName {
		return fmt.Errorf("a request that isn't as enrolled: %w", ErrPermissionDenied)
	}
	return nil
}

// Decide says whether the CA may be asked for r. prior is the issue that r would repeat:
// the first one, or the one that replaced the same serial. It returns false if prior is
// the answer. The enrollment has to be bound and active.
func (e UpstreamEnrollment) Decide(r UpstreamRequest, prior *UpstreamIssue) (bool, error) {
	hash := HashToken(r.Token)
	if !r.Renew && hash != "" && !same(hash, e.TokenHash) {
		return false, fmt.Errorf("another token: %w", ErrPermissionDenied)
	}
	switch {
	case prior != nil && prior.CSRFingerprint == r.CSRFingerprint:
		return false, nil
	case prior != nil:
		return false, fmt.Errorf("another signing request was used: %w", ErrPermissionDenied)
	case r.Renew && (r.Serial == "" || r.Serial != e.Serial):
		return false, fmt.Errorf("not the serial of the current certificate: %w", ErrPermissionDenied)
	case !r.Renew && (hash == "" || e.TokenUsed || e.Status != UpstreamPending):
		return false, fmt.Errorf("no unused token: %w", ErrPermissionDenied)
	}
	return true, nil
}

var (
	oidSAN      = asn1.ObjectIdentifier{2, 5, 29, 17}
	oidKeyUsage = asn1.ObjectIdentifier{2, 5, 29, 15}
	oidEKU      = asn1.ObjectIdentifier{2, 5, 29, 37}
	oidServer   = asn1.ObjectIdentifier{1, 3, 6, 1, 5, 5, 7, 3, 1}
	oidCN       = asn1.ObjectIdentifier{2, 5, 4, 3}
)

// CheckCSR returns the one server name that a signing request asks for. It refuses a
// request for anything else, one that its own key didn't sign, and one that hasn't the
// fingerprint.
func CheckCSR(text, fingerprint string) (string, error) {
	refuse := func(why string) (string, error) { return "", invalid("csr_pem", "%s", why) }
	block, rest := pem.Decode([]byte(text))
	if block == nil || block.Type != "CERTIFICATE REQUEST" || len(bytes.TrimSpace(rest)) > 0 || !strings.HasPrefix(strings.TrimSpace(text), "-----BEGIN") {
		return refuse("want one PKCS#10 request as PEM")
	}
	sum := sha256.Sum256(block.Bytes)
	if hex.EncodeToString(sum[:]) != fingerprint {
		return "", invalid("csr_fingerprint", "isn't the SHA-256 of the DER request in lower-case hex")
	}
	csr, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		return refuse("can't be read")
	}
	if csr.CheckSignature() != nil {
		return refuse("isn't signed by its own key")
	}
	sans := 0
	for _, x := range csr.Extensions {
		switch {
		case x.Id.Equal(oidSAN):
			var names []asn1.RawValue // also those of kinds that x509 leaves out
			if rest, err := asn1.Unmarshal(x.Value, &names); err != nil || len(rest) > 0 {
				return refuse("has a subject alternative name that can't be read")
			}
			sans += len(names)
		case x.Id.Equal(oidEKU):
			var uses []asn1.ObjectIdentifier
			if rest, err := asn1.Unmarshal(x.Value, &uses); err != nil || len(rest) > 0 || len(uses) != 1 || !uses[0].Equal(oidServer) {
				return refuse("asks for another use than server authentication")
			}
		case x.Id.Equal(oidKeyUsage):
		default:
			return refuse("asks for an extension that isn't allowed")
		}
	}
	if sans != 1 || len(csr.DNSNames) != 1 {
		return refuse("want exactly one subject alternative name, a DNS name")
	}
	name := csr.DNSNames[0]
	if CheckServerName(name) != nil {
		return refuse("want a full DNS name in lower case, without a wildcard")
	}
	for _, a := range csr.Subject.Names {
		if !a.Type.Equal(oidCN) || a.Value != name {
			return refuse("has a subject that isn't the DNS name")
		}
	}
	return name, nil
}

// UpstreamTLSStore keeps the enrollments and what was issued for them.
type UpstreamTLSStore interface {
	// EnsureUpstreamEnrollment records e for an operation that must be open, unless
	// its slot has one of that generation, and returns the recorded one.
	EnsureUpstreamEnrollment(ctx context.Context, op OperationID, e UpstreamEnrollment) (UpstreamEnrollment, error)
	UpstreamEnrollments(ctx context.Context, id InstallationID) ([]UpstreamEnrollment, error)
	SetUpstreamDrive(ctx context.Context, id, drive string) error
	// SetUpstreamToken replaces the token. It fails with ErrPermissionDenied once
	// one was used, or the enrollment is retired.
	SetUpstreamToken(ctx context.Context, id, hash string) error
	RetireUpstreamEnrollment(ctx context.Context, id string) error
	// DiscardUpstreamEnrollment says that the drive of a retired one is gone.
	DiscardUpstreamEnrollment(ctx context.Context, id string) error

	// BeginUpstreamIssue checks r, for serverName, and records that the CA is about to
	// be asked, all in one transaction. fresh is false if that was done before: then it
	// returns that issue. Its status is UpstreamRetired, without a certificate, if the
	// enrollment is retired or its generation isn't active any more. That comes first.
	BeginUpstreamIssue(ctx context.Context, r UpstreamRequest, serverName string) (issue UpstreamIssue, fresh bool, err error)
	// FinishUpstreamIssue records the certificate, however late, and returns the issue
	// as it may be given out now: see BeginUpstreamIssue.
	FinishUpstreamIssue(ctx context.Context, operation string, c UpstreamCertificate) (UpstreamIssue, error)
	// AbandonUpstreamIssue forgets an issue that the CA certainly refused.
	AbandonUpstreamIssue(ctx context.Context, operation string) error
}

// UpstreamSigner has certificates signed. It checks what the CA returns.
type UpstreamSigner interface {
	// SignUpstream fails with ErrRefused if certainly nothing was issued. After any
	// other error there may be a certificate.
	SignUpstream(ctx context.Context, csr, serverName string) (UpstreamCertificate, error)
}

// UpstreamProber looks at the certificate that an app really shows.
type UpstreamProber interface {
	// ProbeUpstream makes a TLS connection. It fails with ErrUpstreamIdentity if the
	// certificate isn't the right one, and with ErrUnavailable if there is none to see.
	ProbeUpstream(ctx context.Context, at Address, serverName string, source CASource) error
}

// CredentialState is how far Nexus is with a credential on a drive.
type CredentialState string

// The states that matter. Any other one means that it isn't there yet.
const (
	CredentialEnrolled CredentialState = "enrolled"
	CredentialFailed   CredentialState = "failed"
	CredentialRetired  CredentialState = "retired"
)

// CredentialDrives keeps the keys of apps, on the node where each app runs. Nexus
// answers for a drive only on its own node.
type CredentialDrives interface {
	// IssuerProfiles returns those that the node can use now. It fails with
	// ErrUnavailable if the node can't enroll, or isn't the one asked for.
	IssuerProfiles(ctx context.Context, node string) ([]string, error)
	// CreateCredentialDrive makes the drive of e once, on its node.
	CreateCredentialDrive(ctx context.Context, e UpstreamEnrollment) (string, error)
	// EnrollCredential has the node make the key and ask for its certificate.
	EnrollCredential(ctx context.Context, e UpstreamEnrollment, token Secret) (CredentialState, error)
	// Credential fails with ErrNotFound if the node was never asked for it.
	Credential(ctx context.Context, e UpstreamEnrollment) (CredentialState, error)
	// AttachCredential gives the drive to the VM of e, read-only, and checks that no
	// other has it.
	AttachCredential(ctx context.Context, e UpstreamEnrollment) error
	// DiscardCredential retires the credential and removes the drive, if they are
	// there. The VM must have stopped.
	DiscardCredential(ctx context.Context, e UpstreamEnrollment) error
}

// UpstreamTLSPath is where a component finds client.crt, client.key and ca.crt for a
// slot.
func UpstreamTLSPath(slot string) string { return "/etc/starport/upstream-tls/" + slot }

// UpstreamTLSEnv returns the variable that tells a component that path.
func UpstreamTLSEnv(slot string) string {
	return "STARPORT_UPSTREAM_TLS_" + strings.ToUpper(strings.ReplaceAll(slot, "-", "_"))
}
