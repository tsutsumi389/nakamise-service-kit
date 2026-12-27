// Package config は環境変数から設定を読む。
package config

import (
	"fmt"
	"os"
)

// Get は環境変数を返す。未設定または空なら fallback を返す。
func Get(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// Require は必須の環境変数を返す。
func Require(key string) (string, error) {
	v := os.Getenv(key)
	if v == "" {
		return "", fmt.Errorf("環境変数 %s が設定されていません", key)
	}
	return v, nil
}
