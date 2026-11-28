package auth

import (
	"fmt"
	"sync/atomic"
	"time"

	"github.com/go-redis/redis/v8"
	"github.com/unluckythoughts/go-microservice/v2/utils"
	"go.uber.org/zap"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
	"gorm.io/gorm"
)

type Service struct {
	db           *gorm.DB
	cache        *redis.Client
	l            *zap.Logger
	ignoreRoutes []string
	jwtKey       string
	jwtIssuer    string
	jwtAudience  string
	tokenValid   time.Duration
	// Roles are defined as a map where the key is Role and the value is the role name
	// Higher value Roles have more privileges and can access all resources of lower value Roles
	userRoles                map[Role]string
	defaultMobileCountryCode string
	GoogleOauthConfig        oauth2.Config
	appleOAuth               *appleOAuth
	// cleanupRunning guards against overlapping expired-token cleanups
	cleanupRunning atomic.Bool
}

type Options struct {
	// DB is the database connection, if nil, it will use the default database connection
	DB *gorm.DB
	// Cache is an optional Redis client used for token invalidation on logout.
	// If nil, logout will only clear the session cookie (bearer tokens remain valid until expiry).
	Cache *redis.Client
	// Logger is the logger to use, if nil, it will use the default logger
	Logger *zap.Logger
	// JwtKey is the secret key used to sign JWT tokens
	// If empty, it will panic
	JwtKey string `env:"AUTH_JWT_KEY"`
	// JWTIssuer is the "iss" claim value in generated tokens
	// Default is "microservice"
	JWTIssuer string `env:"AUTH_JWT_ISSUER" envDefault:"microservice"`
	// JWTAudience is the "aud" claim value in generated tokens
	// Default is "api"
	JWTAudience string `env:"AUTH_JWT_AUDIENCE" envDefault:"api"`
	// TokenValidInHours is the duration for which the JWT token is valid
	// Default is 4 hours
	TokenValidInHours uint `env:"AUTH_TOKEN_VALID" envDefault:"4"`
	// IgnoreRoutes are the routes that do not require authentication
	// Default is /api/v1/auth/login
	// This can be a comma-separated list of routes
	// e.g. /api/v1/auth/login,/api/v1/auth/register
	IgnoreRoutes []string
	// Roles are defined as a map where the key is UserRole(uint) and the value is the role name.
	// Higher Role has more privileges and can access all resources of lower Role.
	// Default roles are 0:user, 99:admin
	UserRoles map[Role]string
	// Default Mobile country code for new users
	DefaultMobileCountryCode string `env:"AUTH_DEFAULT_MOBILE_COUNTRY_CODE" envDefault:"+1"`

	// GoogleOauth contains the configuration for Google OAuth
	GoogleOauth struct {
		ClientID     string `env:"CLIENT_ID"`
		ClientSecret string `env:"CLIENT_SECRET"`
	} `envPrefix:"AUTH_GOOGLE_"`

	// AppleOauth contains the configuration for Sign in with Apple.
	// All fields are required to enable it.
	AppleOauth struct {
		// TeamID is the Apple Developer Team ID
		TeamID string `env:"TEAM_ID"`
		// ClientID is the Services ID (web) or bundle ID (native apps)
		ClientID string `env:"CLIENT_ID"`
		// KeyID is the ID of the Sign in with Apple private key
		KeyID string `env:"KEY_ID"`
		// PrivateKey is the PEM contents of the .p8 key file (escaped "\n" newlines are accepted)
		PrivateKey string `env:"PRIVATE_KEY"`
	} `envPrefix:"AUTH_APPLE_"`
}

func getOptions(override Options) Options {
	opts := Options{}
	utils.ParseEnvironmentVars(&opts)

	if override.DB != nil {
		opts.DB = override.DB
	}
	if override.Cache != nil {
		opts.Cache = override.Cache
	}
	if override.Logger != nil {
		opts.Logger = override.Logger
	} else {
		panic("Logger is required for auth service")
	}
	if override.JwtKey != "" {
		opts.JwtKey = override.JwtKey
	} else {
		var err error
		opts.JwtKey, err = utils.GenerateRandomString(32)
		if err != nil {
			panic(err)
		}
		opts.Logger.Info("Generated random JWT key for auth service")
		opts.Logger.Debug("JWT key loaded", zap.Int("length", len(opts.JwtKey)))
	}
	if override.JWTIssuer != "" {
		opts.JWTIssuer = override.JWTIssuer
	}
	if override.JWTAudience != "" {
		opts.JWTAudience = override.JWTAudience
	}
	if override.TokenValidInHours > 0 {
		opts.TokenValidInHours = override.TokenValidInHours
	}
	if override.DefaultMobileCountryCode != "" {
		opts.DefaultMobileCountryCode = override.DefaultMobileCountryCode
	}
	if override.GoogleOauth.ClientID != "" && override.GoogleOauth.ClientSecret != "" {
		opts.GoogleOauth.ClientID = override.GoogleOauth.ClientID
		opts.GoogleOauth.ClientSecret = override.GoogleOauth.ClientSecret
	}

	if override.AppleOauth.TeamID != "" && override.AppleOauth.ClientID != "" &&
		override.AppleOauth.KeyID != "" && override.AppleOauth.PrivateKey != "" {
		opts.AppleOauth = override.AppleOauth
	}

	opts.IgnoreRoutes = override.IgnoreRoutes
	opts.UserRoles = override.UserRoles

	return opts
}

func New(override Options) *Service {
	opts := getOptions(override)

	s := &Service{
		db:           opts.DB,
		cache:        opts.Cache,
		l:            opts.Logger,
		ignoreRoutes: opts.IgnoreRoutes,
		jwtKey:       opts.JwtKey,
		jwtIssuer:    opts.JWTIssuer,
		jwtAudience:  opts.JWTAudience,
		tokenValid:   time.Duration(opts.TokenValidInHours) * time.Hour,
	}

	if len(opts.UserRoles) == 0 {
		opts.UserRoles = map[Role]string{
			1:  "user",
			99: "admin",
		}
	}

	if opts.GoogleOauth.ClientID != "" && opts.GoogleOauth.ClientSecret != "" {
		s.GoogleOauthConfig = oauth2.Config{
			ClientID:     opts.GoogleOauth.ClientID,
			ClientSecret: opts.GoogleOauth.ClientSecret,
			Scopes: []string{
				"https://www.googleapis.com/auth/userinfo.email",
				"https://www.googleapis.com/auth/userinfo.profile",
			},
			Endpoint: google.Endpoint,
		}
	}

	if a := opts.AppleOauth; a.TeamID != "" && a.ClientID != "" && a.KeyID != "" && a.PrivateKey != "" {
		apple, err := newAppleOAuth(a.TeamID, a.ClientID, a.KeyID, a.PrivateKey)
		if err != nil {
			s.l.Error("Sign in with Apple disabled", zap.Error(err))
		} else {
			s.appleOAuth = apple
		}
	}

	s.defaultMobileCountryCode = opts.DefaultMobileCountryCode

	return s
}

// RoleName returns the name of the role for the given Role
func (s *Service) RoleName(role Role) string {
	return s.userRoles[role]
}

// addIgnoreRoute adds the given routes to the ignore list
// These routes do not require authentication
// This is useful for routes like login, register, etc.
func (s *Service) AddIgnoreRoute(routes ...string) {
	s.ignoreRoutes = append(s.ignoreRoutes, routes...)
}

// FormatMobileNumber formats the mobile number to include the default country code
func (s *Service) FormatMobileNumber(mobile string) string {
	if mobile == "" {
		return ""
	}

	if len(mobile) <= 10 {
		mobile = fmt.Sprintf("%s %s", s.defaultMobileCountryCode, mobile)
		return mobile
	}

	mobile = fmt.Sprintf("%s %s", mobile[:len(mobile)-10], mobile[len(mobile)-10:])
	return mobile
}

// GetUserRoles returns the map of user roles defined in the Auth.
// It does not take any input parameters and returns a map where the key is Role and the value is the role name.
func (s *Service) GetUserRoles() map[Role]string {
	return s.userRoles
}
