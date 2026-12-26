package auth

import (
	"errors"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

type JWTManager struct {
	secret []byte
	ttl    time.Duration
}

type accessClaims struct {
	UserID int64 `json:"user_id"`
	jwt.RegisteredClaims
}

func NewJWTManager(secret string, ttl time.Duration) *JWTManager {
	return &JWTManager{secret: []byte(secret), ttl: ttl}
}

func (m *JWTManager) IssueAccessToken(actor Actor) (string, error) {
	if m == nil || len(m.secret) == 0 {
		return "", errors.New("jwt secret is required")
	}
	if m.ttl < time.Second {
		return "", errors.New("access token TTL must be at least one second")
	}
	if !actor.Authenticated() {
		return "", errors.New("actor is not authenticated")
	}
	now := time.Now().UTC().Truncate(time.Second)
	claims := accessClaims{
		UserID: actor.UserID,
		RegisteredClaims: jwt.RegisteredClaims{
			ExpiresAt: jwt.NewNumericDate(now.Add(m.ttl)),
			IssuedAt:  jwt.NewNumericDate(now),
		},
	}
	return jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(m.secret)
}

func (m *JWTManager) ExpiresIn() int64 {
	return int64(m.ttl / time.Second)
}

func (m *JWTManager) ParseAccessToken(tokenString string) (Actor, error) {
	if m == nil || len(m.secret) == 0 {
		return Actor{}, errors.New("jwt secret is required")
	}
	var claims accessClaims
	token, err := jwt.ParseWithClaims(tokenString, &claims, func(*jwt.Token) (any, error) {
		return m.secret, nil
	}, jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}), jwt.WithExpirationRequired(), jwt.WithIssuedAt())
	if err != nil {
		return Actor{}, err
	}
	if !token.Valid || claims.UserID <= 0 || claims.IssuedAt == nil {
		return Actor{}, errors.New("invalid access token")
	}
	return Actor{UserID: claims.UserID}, nil
}
