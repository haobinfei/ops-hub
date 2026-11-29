package auth

import (
	"errors"
	"strings"

	"golang.org/x/crypto/bcrypt"
)

// MinPasswordLen 是内部系统的最低要求。管理后台能改所有人的密码，
// 所以下限不能太低；12 位、非纯数字足够挡住弱口令。
const MinPasswordLen = 12

var (
	ErrPasswordTooShort = errors.New("密码至少 12 位")
	ErrPasswordTooWeak  = errors.New("密码不能是纯数字，也不能和邮箱相同")
)

func CheckPasswordPolicy(email, pw string) error {
	if len([]rune(pw)) < MinPasswordLen {
		return ErrPasswordTooShort
	}
	if pw == email || strings.EqualFold(pw, strings.Split(email, "@")[0]) {
		return ErrPasswordTooWeak
	}
	allDigit := true
	for _, r := range pw {
		if r < '0' || r > '9' {
			allDigit = false
			break
		}
	}
	if allDigit {
		return ErrPasswordTooWeak
	}
	return nil
}

func HashPassword(pw string) (string, error) {
	b, err := bcrypt.GenerateFromPassword([]byte(pw), 12)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// VerifyPassword 恒定返回 error（bcrypt 自带恒定时间比较）。
func VerifyPassword(hash, pw string) bool {
	return bcrypt.CompareHashAndPassword([]byte(hash), []byte(pw)) == nil
}
