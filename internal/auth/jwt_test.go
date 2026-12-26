package auth

import (
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

func TestJWTManagerIssueAndParseAccessToken(t *testing.T) {
	manager := NewJWTManager(t.Name(), time.Hour)
	actor := Actor{UserID: 42, Roles: []Role{"admin", "reviewer"}, Permissions: []Permission{"audit.read"}, RequestID: "request"}
	raw, err := manager.IssueAccessToken(actor)
	if err != nil {
		t.Fatalf("IssueAccessToken: %v", err)
	}
	parsed, err := manager.ParseAccessToken(raw)
	if err != nil {
		t.Fatalf("ParseAccessToken: %v", err)
	}
	if parsed.UserID != actor.UserID || len(parsed.Roles) != 0 || len(parsed.Permissions) != 0 || parsed.RequestID != "" {
		t.Fatalf("unexpected parsed identity: %+v", parsed)
	}
	claims := jwt.MapClaims{}
	_, err = jwt.ParseWithClaims(raw, claims, func(*jwt.Token) (any, error) { return manager.secret, nil }, jwt.WithValidMethods([]string{"HS256"}))
	if err != nil {
		t.Fatal(err)
	}
	issuedAt, err := claims.GetIssuedAt()
	if err != nil || issuedAt == nil {
		t.Fatal("missing issue time")
	}
	expiresAt, err := claims.GetExpirationTime()
	if err != nil || expiresAt == nil || expiresAt.Sub(issuedAt.Time) != time.Hour || manager.ExpiresIn() != 3600 {
		t.Fatal("unexpected expiry")
	}
	if len(claims) != 3 || claims["user_id"] != float64(actor.UserID) {
		t.Fatal("access token must contain only user_id, iat and exp")
	}
	if _, err := NewJWTManager(t.Name()+"-other", time.Hour).ParseAccessToken(raw); err == nil {
		t.Fatal("accepted token signed with another key")
	}
}

func TestJWTManagerRejectsInvalidTokens(t *testing.T) {
	manager := NewJWTManager(t.Name(), time.Minute)
	now := time.Now().Unix()
	for _, tc := range []struct {
		name   string
		method jwt.SigningMethod
		claims jwt.MapClaims
	}{
		{"expired", jwt.SigningMethodHS256, jwt.MapClaims{"user_id": 1, "iat": now - 60, "exp": now - 1}},
		{"no expiry", jwt.SigningMethodHS256, jwt.MapClaims{"user_id": 1, "iat": now}},
		{"no issue time", jwt.SigningMethodHS256, jwt.MapClaims{"user_id": 1, "exp": now + 60}},
		{"future issue time", jwt.SigningMethodHS256, jwt.MapClaims{"user_id": 1, "iat": now + 30, "exp": now + 60}},
		{"nonpositive id", jwt.SigningMethodHS256, jwt.MapClaims{"user_id": 0, "iat": now, "exp": now + 60}},
		{"wrong algorithm", jwt.SigningMethodHS384, jwt.MapClaims{"user_id": 1, "iat": now, "exp": now + 60}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := jwt.NewWithClaims(tc.method, tc.claims).SignedString(manager.secret)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := manager.ParseAccessToken(raw); err == nil {
				t.Fatal("invalid token accepted")
			}
		})
	}
}

func TestJWTManagerRejectsInvalidInputs(t *testing.T) {
	for _, manager := range []*JWTManager{nil, NewJWTManager("", time.Minute), NewJWTManager(t.Name(), 0)} {
		if _, err := manager.IssueAccessToken(Actor{UserID: 1}); err == nil {
			t.Fatal("issued token with invalid configuration")
		}
	}
	if _, err := NewJWTManager(t.Name(), time.Minute).IssueAccessToken(Actor{}); err == nil {
		t.Fatal("issued token to anonymous actor")
	}
}
