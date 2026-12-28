// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"net/http"

	starportv1 "github.com/Work-Fort/Proto/gen/go/workfort/starport/v1"
	"google.golang.org/protobuf/proto"

	"github.com/Work-Fort/Starport/internal/domain"
)

var upstreamStatuses = map[domain.UpstreamStatus]starportv1.UpstreamTLSEnrollmentStatus{
	domain.UpstreamPending: starportv1.UpstreamTLSEnrollmentStatus_UPSTREAM_TLS_ENROLLMENT_STATUS_PENDING,
	domain.UpstreamIssued:  starportv1.UpstreamTLSEnrollmentStatus_UPSTREAM_TLS_ENROLLMENT_STATUS_ISSUED,
	domain.UpstreamRetired: starportv1.UpstreamTLSEnrollmentStatus_UPSTREAM_TLS_ENROLLMENT_STATUS_RETIRED,
	domain.UpstreamUnknown: starportv1.UpstreamTLSEnrollmentStatus_UPSTREAM_TLS_ENROLLMENT_STATUS_UNKNOWN_OUTCOME,
}

// upstreamTLS serves the calls that only nodes may make.
func (a *API) upstreamTLS(mux *http.ServeMux, identify Identify) {
	handle := func(action string, run func(c call, node string) (proto.Message, error)) {
		mux.HandleFunc("POST /api/v1/internal/upstream-tls/enrollments/{enrollment}/"+action, func(w http.ResponseWriter, r *http.Request) {
			out, err := func() (proto.Message, error) {
				who, err := identify(r)
				if err != nil {
					return nil, err
				}
				node := a.Nodes[who]
				if node == "" { // whatever else it may do
					return nil, domain.ErrPermissionDenied
				}
				return run(call{Request: r, who: who}, node)
			}()
			if err != nil {
				refuse(w, err)
				return
			}
			writeProto(w, http.StatusOK, out)
		})
	}
	issue := func(c call, node string, r domain.UpstreamRequest) (string, starportv1.UpstreamTLSEnrollmentStatus, *starportv1.IssuedUpstreamCertificate, error) {
		if r.EnrollmentID == "" || r.EnrollmentID != c.PathValue("enrollment") {
			return "", 0, nil, &domain.FieldError{Field: "enrollment_id", Problem: "isn't the one of the path", Kind: domain.ErrInvalid}
		}
		i, name, err := a.Upstream.Issue(c.Context(), node, r)
		if err != nil {
			return "", 0, nil, err
		}
		var issued *starportv1.IssuedUpstreamCertificate
		if i.Status == domain.UpstreamIssued {
			issued = &starportv1.IssuedUpstreamCertificate{CertificatePem: i.Certificate.ChainPEM, CaPem: i.Certificate.CAPEM,
				CertSerial: i.Certificate.Serial, CertSha256: i.Certificate.SHA256, NotBefore: toTime(i.Certificate.NotBefore),
				NotAfter: toTime(i.Certificate.NotAfter), IssuerOperationId: i.OperationID, DnsServerName: name}
		}
		return r.EnrollmentID, upstreamStatuses[i.Status], issued, nil
	}
	handle("sign", func(c call, node string) (proto.Message, error) {
		in := &starportv1.SignUpstreamTLSEnrollmentCSRRequest{}
		if err := decode(c, in); err != nil {
			return nil, err
		}
		token := domain.NewSecret([]byte(in.GetEnrollmentToken()))
		defer token.Wipe()
		id, status, issued, err := issue(c, node, domain.UpstreamRequest{EnrollmentID: in.GetEnrollmentId(), Node: in.GetNodeId(),
			PrincipalID: in.GetPrincipalId(), DriveID: in.GetDriveId(), CSR: in.GetCsrPem(), CSRFingerprint: in.GetCsrFingerprint(), Token: token})
		if err != nil {
			return nil, err
		}
		return &starportv1.SignUpstreamTLSEnrollmentCSRResponse{EnrollmentId: id, Status: status, Certificate: issued}, nil
	})
	handle("renew", func(c call, node string) (proto.Message, error) {
		in := &starportv1.RenewUpstreamTLSCertificateRequest{}
		if err := decode(c, in); err != nil {
			return nil, err
		}
		id, status, issued, err := issue(c, node, domain.UpstreamRequest{EnrollmentID: in.GetEnrollmentId(), Node: in.GetNodeId(),
			PrincipalID: in.GetPrincipalId(), DriveID: in.GetDriveId(), CSR: in.GetCsrPem(), CSRFingerprint: in.GetCsrFingerprint(),
			Renew: true, Serial: in.GetCurrentCertSerial()})
		if err != nil {
			return nil, err
		}
		return &starportv1.RenewUpstreamTLSCertificateResponse{EnrollmentId: id, Status: status, Certificate: issued}, nil
	})
}
