package pgwire

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"strconv"
	"strings"
)

const scramIterations = 4096

var errBadPassword = errors.New("the password is wrong")

// scramCreds is what the server keeps instead of the password.
type scramCreds struct {
	salt      []byte
	iter      int
	storedKey []byte
	serverKey []byte
}

func hmacSHA256(key, msg []byte) []byte {
	h := hmac.New(sha256.New, key)
	h.Write(msg)
	return h.Sum(nil)
}

// hi is PBKDF2 with HMAC-SHA-256 for one block of output, 32 bytes, which is
// what SCRAM calls Hi.
func hi(password string, salt []byte, iter int) []byte {
	mac := hmac.New(sha256.New, []byte(password))
	mac.Write(salt)
	mac.Write([]byte{0, 0, 0, 1})
	u := mac.Sum(nil)
	out := append([]byte(nil), u...)
	for i := 1; i < iter; i++ {
		mac.Reset()
		mac.Write(u)
		u = mac.Sum(nil)
		for j := range out {
			out[j] ^= u[j]
		}
	}
	return out
}

func newCreds(password string, salt []byte, iter int) scramCreds {
	salted := hi(password, salt, iter)
	clientKey := hmacSHA256(salted, []byte("Client Key"))
	stored := sha256.Sum256(clientKey)
	return scramCreds{salt: salt, iter: iter, storedKey: stored[:], serverKey: hmacSHA256(salted, []byte("Server Key"))}
}

func randomNonce() string {
	b := make([]byte, 18)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return base64.StdEncoding.EncodeToString(b)
}

// scramServer is the server side of one SCRAM-SHA-256 exchange (RFC 5802 and
// RFC 7677). Channel binding is not offered, since there is no TLS yet.
type scramServer struct {
	creds           scramCreds
	snonce          string
	gs2             string
	clientFirstBare string
	serverFirst     string
	nonce           string
}

func newScramServer(creds scramCreds, snonce string) *scramServer {
	return &scramServer{creds: creds, snonce: snonce}
}

// first reads the client's first message and returns the server's first.
func (s *scramServer) first(msg string) (string, error) {
	if !strings.HasPrefix(msg, "n,,") && !strings.HasPrefix(msg, "y,,") {
		return "", errors.New("channel binding is not supported")
	}
	s.gs2 = msg[:3]
	s.clientFirstBare = msg[3:]
	cnonce := ""
	for _, attr := range strings.Split(s.clientFirstBare, ",") {
		if strings.HasPrefix(attr, "r=") {
			cnonce = attr[2:]
		}
	}
	if cnonce == "" {
		return "", errors.New("the first message has no nonce")
	}
	s.nonce = cnonce + s.snonce
	s.serverFirst = "r=" + s.nonce + ",s=" + base64.StdEncoding.EncodeToString(s.creds.salt) + ",i=" + strconv.Itoa(s.creds.iter)
	return s.serverFirst, nil
}

// final checks the client's proof and returns the server's signature message.
func (s *scramServer) final(msg string) (string, error) {
	i := strings.LastIndex(msg, ",p=")
	if i < 0 {
		return "", errors.New("the final message has no proof")
	}
	without := msg[:i]
	proof, err := base64.StdEncoding.DecodeString(msg[i+3:])
	if err != nil || len(proof) != sha256.Size {
		return "", errors.New("the proof is malformed")
	}
	parts := strings.Split(without, ",")
	if len(parts) < 2 || parts[0] != "c="+base64.StdEncoding.EncodeToString([]byte(s.gs2)) || parts[1] != "r="+s.nonce {
		return "", errors.New("the final message does not match the first")
	}

	authMessage := []byte(s.clientFirstBare + "," + s.serverFirst + "," + without)
	clientSig := hmacSHA256(s.creds.storedKey, authMessage)
	clientKey := make([]byte, len(proof))
	for j := range proof {
		clientKey[j] = proof[j] ^ clientSig[j]
	}
	sum := sha256.Sum256(clientKey)
	if subtle.ConstantTimeCompare(sum[:], s.creds.storedKey) != 1 {
		return "", errBadPassword
	}
	serverSig := hmacSHA256(s.creds.serverKey, authMessage)
	return "v=" + base64.StdEncoding.EncodeToString(serverSig), nil
}
