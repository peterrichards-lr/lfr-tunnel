package server

import (
	"crypto/rsa"
	"crypto/x509"
	"lfr-tunnel/pkg/config"
	"lfr-tunnel/pkg/db"
	"sync"
)

// PortalService encapsulates the core business logic of the dashboard and API
// decoupling it from HTTP specific objects like ResponseWriter and Request.
type PortalService interface {
	GetMe(user *db.User) (*db.User, error)
	UpdateMe(user *db.User, first, last, prefName, tz, theme, notifs, lang *string) error
	UpdateOnboarding(user *db.User) error
	ListTokens(user *db.User) ([]*db.PersonalAccessToken, error)
	CreateToken(user *db.User, name, expiresAt, ip string) (string, *db.PersonalAccessToken, error)
	DeleteToken(user *db.User, tokenID string, ip string) error
	DeleteAccount(user *db.User, ip string) error

	MFASetup(user *db.User) (string, string, error)
	MFAEnable(user *db.User, secret, code, ip string) error
	MFADisable(user *db.User, code, ip string) error
	MFAVerify(tempToken, code, ip string) (*db.User, string, error)

	ListReservations(user *db.User) ([]*db.SubdomainReservation, int, int, int, int, error)
	CreateReservation(user *db.User, subdomain, domain, ip string) (*db.SubdomainReservation, error)
	// CreateCustomDomain is separate from CreateReservation rather than a mode of it: the two
	// validate opposite things and differ on expiry, quota and what a conflict means (#2222).
	CreateCustomDomain(user *db.User, domain, ip string) (*db.SubdomainReservation, error)
	DeleteReservation(user *db.User, idStr, ip string) (*db.SubdomainReservation, error)
	RequestExtension(user *db.User, idStr, ip string) (*db.SubdomainReservation, error)
	PromoteReservation(user *db.User, subdomain, domain, ip string) (*db.SubdomainReservation, error)
	UpdateReservationAccessControl(user *db.User, subdomain, domain, accessMode, passcode, whitelistIPs string, scanRequestBodies *bool, ip string) error

	ListInvitations(user *db.User) ([]*db.GuestInvitation, error)
	CreateInvitation(user *db.User, subdomain, domain, name, email string, validityDays int, ip, portalURL, scheme, host string) (*db.GuestInvitation, string, error)
	DeleteInvitation(user *db.User, idStr, ip string) error
	ClaimInvitation(token, pfxPassword, ip string) ([]byte, *db.GuestInvitation, error)
	CSRSignInvitation(token string, csr []byte, ip string) ([]byte, *db.GuestInvitation, error)

	// AdminListExtensions returns the queue, each entry naming what kind of resource it is
	// and whether this gateway will accept a permanent grant for it (#2267).
	AdminListExtensions() ([]*ExtensionRequestView, error)
	AdminApproveExtension(actor, idStr string, days int, permanent bool, ip string) (*db.SubdomainReservation, error)
	AdminDemoteReservation(actor, idStr, ip string) (*db.SubdomainReservation, error)
	AdminOverrideLimit(actor, key string, maxReservations *int, ip string) (*db.User, error)
	AdminOverrideTunnelsLimit(actor, key string, maxActiveTunnels *int, ip string) (*db.User, error)
	AdminOverridePreferredDomain(actor, key, domain, ip string) (*db.User, error)

	// The `approval` state of never_expires.tokens (#2267). Subdomains and custom domains
	// reach the same place through RequestExtension/AdminApproveExtension above; tokens had
	// no way for a holder to ask at all.
	RequestTokenPermanence(user *db.User, tokenID, ip string) (*db.PersonalAccessToken, error)
	AdminListTokenPermanenceRequests() ([]*PermanenceRequestView, error)
	// ResolvePermanenceAfterAdminGrant returns the token when it answered a request, so the
	// caller can tell the holder (#2344); nil when there was nothing to resolve.
	ResolvePermanenceAfterAdminGrant(patID int64, actor, ip string) *db.PersonalAccessToken
	AdminDecideTokenPermanence(actor, idStr string, grant bool, ip string) (*db.PersonalAccessToken, error)
}

type portalService struct {
	db  *db.DB
	cfg *config.ServerConfig
	// sendAlert raises an operational alert to the owner. A function rather than the
	// *NotificationService this used to hold, because that field existed for exactly one
	// SendAdminAlert call and the alert send now goes through Server.sendAdminAlert so its
	// failures are recorded like every other notification's (#1732).
	sendAlert func(settingKey, subject, htmlBody string)
	portalMap *sync.Map
	sessions  *portalSessionStore
	caCert    *x509.Certificate
	caKey     *rsa.PrivateKey
}

func NewPortalService(database *db.DB, cfg *config.ServerConfig, sendAlert func(settingKey, subject, htmlBody string), pMap *sync.Map, caCert *x509.Certificate, caKey *rsa.PrivateKey) PortalService {
	return &portalService{
		db:        database,
		cfg:       cfg,
		sendAlert: sendAlert,
		portalMap: pMap,
		sessions:  newPortalSessionStore(pMap, database),
		caCert:    caCert,
		caKey:     caKey,
	}
}
