package auth

import (
	"strings"
	"testing"
)

func TestHashPasswordAndVerify(t *testing.T) {
	hash, err := HashPassword("correct horse battery staple")
	if err != nil {
		t.Fatalf("HashPassword() error = %v", err)
	}
	if hash == "correct horse battery staple" {
		t.Fatal("HashPassword() returned plaintext")
	}

	if !VerifyPassword(hash, "correct horse battery staple") {
		t.Fatal("VerifyPassword() = false, want true")
	}
	if VerifyPassword(hash, "wrong password") {
		t.Fatal("VerifyPassword() = true for wrong password")
	}
}

func TestHashPasswordRejectsEmptyPassword(t *testing.T) {
	if _, err := HashPassword(""); err == nil {
		t.Fatal("HashPassword(empty) error = nil, want error")
	}
}

func TestPasswordByteLimit(t *testing.T) {
	maximum := strings.Repeat("字", MaxPasswordBytes/3)
	hash, err := HashPassword(maximum)
	if err != nil || !VerifyPassword(hash, maximum) {
		t.Fatal("valid bcrypt input boundary failed")
	}
	if VerifyPassword(hash, maximum+"x") {
		t.Fatal("overlong password matched its prefix")
	}
	if _, err := HashPassword(maximum + "x"); err == nil {
		t.Fatal("overlong password accepted")
	}
}
