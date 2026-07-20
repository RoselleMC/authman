package agent

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

func VerifyTicket(raw string, publicKey ed25519.PublicKey, nodeID string, assetID string, now time.Time) (TicketClaims, error) {
	parts := strings.Split(raw, ".")
	if len(parts) != 2 {
		return TicketClaims{}, fmt.Errorf("invalid ticket encoding")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return TicketClaims{}, fmt.Errorf("invalid ticket payload")
	}
	signature, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || len(signature) != ed25519.SignatureSize {
		return TicketClaims{}, fmt.Errorf("invalid ticket signature")
	}
	if len(publicKey) != ed25519.PublicKeySize || !ed25519.Verify(publicKey, payload, signature) {
		return TicketClaims{}, fmt.Errorf("ticket signature verification failed")
	}
	var claims TicketClaims
	if err := json.Unmarshal(payload, &claims); err != nil {
		return TicketClaims{}, fmt.Errorf("invalid ticket claims")
	}
	if claims.Version != 1 || claims.NodeID != nodeID || claims.AssetID != assetID || strings.TrimSpace(claims.DeliveryID) == "" {
		return TicketClaims{}, fmt.Errorf("ticket scope mismatch")
	}
	if claims.ExpiresAt <= now.Unix() {
		return TicketClaims{}, fmt.Errorf("ticket expired")
	}
	if claims.ExpiresAt > now.Add(2*time.Hour).Unix() {
		return TicketClaims{}, fmt.Errorf("ticket expiry is outside the allowed window")
	}
	return claims, nil
}
