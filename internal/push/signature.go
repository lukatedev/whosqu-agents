package push

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"strconv"
	"strings"
	"time"
)

// DeriveSecret derives a per-device webhook key from a master key and salt.
func DeriveSecret(master []byte, deviceID string, salt []byte) []byte {
	mac := hmac.New(sha256.New, master)
	mac.Write([]byte("whosqu/push/webhook/v1\x00"))
	// Frame the device ID so it cannot overlap the salt.
	mac.Write(binary.BigEndian.AppendUint64(nil, uint64(len(deviceID))))
	mac.Write([]byte(deviceID))
	mac.Write(salt)
	return mac.Sum(nil)
}

func signature(secret []byte, at time.Time, body []byte) string {
	timestamp := strconv.FormatInt(at.Unix(), 10)
	return "t=" + timestamp + ",v1=" + hex.EncodeToString(sign(secret, timestamp, body))
}

func sign(secret []byte, timestamp string, body []byte) []byte {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(timestamp + "."))
	mac.Write(body)
	return mac.Sum(nil)
}

// Verify authenticates the raw webhook body and checks both directions of clock skew.
func Verify(secret []byte, header string, body []byte, now time.Time, tolerance time.Duration) bool {
	if len(secret) == 0 || tolerance < 0 {
		return false
	}
	timestamp, digest, ok := strings.Cut(header, ",v1=")
	if !ok || !strings.HasPrefix(timestamp, "t=") || len(digest) != sha256.Size*2 {
		return false
	}
	timestamp = strings.TrimPrefix(timestamp, "t=")
	seconds, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil || strconv.FormatInt(seconds, 10) != timestamp {
		return false
	}
	nowSeconds := now.Unix()
	// Unsigned subtraction preserves the distance even for extreme timestamps.
	if uint64(max(seconds, nowSeconds))-uint64(min(seconds, nowSeconds)) > uint64(tolerance/time.Second) {
		return false
	}
	decoded, err := hex.DecodeString(digest)
	return err == nil && hmac.Equal(decoded, sign(secret, timestamp, body))
}
