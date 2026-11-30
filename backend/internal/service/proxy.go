package service

import (
	"net"
	"net/url"
	"strconv"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/proxyutil"
)

// ValidateProxyCredentials validates Shadowsocks' method/password pair without
// tightening the authentication rules of existing HTTP and SOCKS proxies.
func ValidateProxyCredentials(protocol, username, password string) error {
	if protocol != "ss" {
		return nil
	}
	// Match the existing Ent MaxLen validators (bytes, not runes).
	if len(username) > 100 || len(password) > 100 {
		return infraerrors.BadRequest("PROXY_SS_CREDENTIALS_INVALID", "Shadowsocks method and password must not exceed 100 bytes")
	}
	if err := proxyutil.ValidateShadowsocksCredentials(username, password); err != nil {
		return infraerrors.BadRequest("PROXY_SS_CREDENTIALS_INVALID", err.Error())
	}
	return nil
}

const (
	FallbackModeNone   = "none"
	FallbackModeProxy  = "proxy"
	FallbackModeDirect = "direct"
)

type Proxy struct {
	ID              int64
	Name            string
	Protocol        string
	Host            string
	Port            int
	Username        string
	Password        string
	Status          string
	RouteGeneration int64
	CreatedAt       time.Time
	UpdatedAt       time.Time
	ExpiresAt       *time.Time
	FallbackMode    string
	BackupProxyID   *int64
	ExpiryWarnDays  int
}

func (p *Proxy) IsActive() bool {
	return p.Status == StatusActive
}

// IsExpired 报告代理是否已过期（基于 expires_at，与 status 无关）。
func (p *Proxy) IsExpired(now time.Time) bool {
	return p.ExpiresAt != nil && !p.ExpiresAt.After(now)
}

func (p *Proxy) URL() string {
	u := &url.URL{
		Scheme: p.Protocol,
		Host:   net.JoinHostPort(p.Host, strconv.Itoa(p.Port)),
	}
	if p.Username != "" && p.Password != "" {
		u.User = url.UserPassword(p.Username, p.Password)
	}
	return u.String()
}

type ProxyWithAccountCount struct {
	Proxy
	AccountCount   int64
	LatencyMs      *int64
	LatencyStatus  string
	LatencyMessage string
	IPAddress      string
	Country        string
	CountryCode    string
	Region         string
	City           string
	Timezone       string
	GeoStatus      string
	GeoReason      string
	GeoCheckedAt   *time.Time
	QualityStatus  string
	QualityScore   *int
	QualityGrade   string
	QualitySummary string
	QualityChecked *int64
	LatencyChecked *time.Time
}

type ProxyAccountSummary struct {
	ID       int64
	Name     string
	Platform string
	Type     string
	Notes    *string
}
