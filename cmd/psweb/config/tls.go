package config

import (
	"bytes"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"log"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"software.sslmate.com/src/go-pkcs12"
)

const (
	// Apple platforms reject TLS server certificates valid for more than 825
	// days, even when they chain to a root the user installed.
	serverCertValidity = 800 * 24 * time.Hour
	// renew the server certificate when it has less than this left
	serverCertRenewBefore = 30 * 24 * time.Hour
)

func caCertPath() string     { return filepath.Join(Config.DataDir, "CA.crt") }
func caKeyPath() string      { return filepath.Join(Config.DataDir, "CA.key") }
func serverCertPath() string { return filepath.Join(Config.DataDir, "server.crt") }
func serverKeyPath() string  { return filepath.Join(Config.DataDir, "server.key") }

// ServerCertFiles returns the paths of server.crt and server.key
func ServerCertFiles() (string, string) {
	return serverCertPath(), serverKeyPath()
}

// CACertPath returns the path of CA.crt
func CACertPath() string {
	return caCertPath()
}

func randomSerial() (*big.Int, error) {
	return rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
}

// writePEM writes a single PEM block to path with the given permissions
func writePEM(path, blockType string, der []byte, perm os.FileMode) error {
	var buf bytes.Buffer
	if err := pem.Encode(&buf, &pem.Block{Type: blockType, Bytes: der}); err != nil {
		return err
	}
	return os.WriteFile(path, buf.Bytes(), perm)
}

// generates Root Certificate Autority CA.crt
func GenerateCA() error {
	// Generate RSA private key
	privKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return err
	}

	// Keys were always written as PKCS#1 under a "PRIVATE KEY" header, and
	// existing CA.key files are read back that way, so keep the format.
	if err := writePEM(caKeyPath(), "PRIVATE KEY", x509.MarshalPKCS1PrivateKey(privKey), 0600); err != nil {
		return err
	}

	serialNumber, err := randomSerial()
	if err != nil {
		return err
	}

	name := "PeerSwap Web UI Local Root CA"
	if hostname := GetHostname(); hostname != "" {
		name += " (" + hostname + ")"
	}

	certTemplate := x509.Certificate{
		SerialNumber: serialNumber,
		Subject: pkix.Name{
			CommonName:   name,
			Organization: []string{"PeerSwap Web UI Local Root CA"},
		},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().AddDate(10, 0, 0), // Valid for 10 years
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLenZero:        true,
	}

	certDER, err := x509.CreateCertificate(rand.Reader, &certTemplate, &certTemplate, privKey.Public().(crypto.PublicKey), privKey)
	if err != nil {
		return err
	}

	if err := writePEM(caCertPath(), "CERTIFICATE", certDER, 0644); err != nil {
		return err
	}

	log.Println("Generated new CA.crt and CA.key")

	return nil
}

func loadCA() (*x509.Certificate, *rsa.PrivateKey, error) {
	caCertPEM, err := os.ReadFile(caCertPath())
	if err != nil {
		return nil, nil, err
	}
	caCertBlock, _ := pem.Decode(caCertPEM)
	if caCertBlock == nil {
		return nil, nil, errors.New("cannot decode CA.crt")
	}
	caCert, err := x509.ParseCertificate(caCertBlock.Bytes)
	if err != nil {
		return nil, nil, err
	}

	caKeyPEM, err := os.ReadFile(caKeyPath())
	if err != nil {
		return nil, nil, err
	}
	caKeyBlock, _ := pem.Decode(caKeyPEM)
	if caKeyBlock == nil {
		return nil, nil, errors.New("cannot decode CA.key")
	}
	caKey, err := x509.ParsePKCS1PrivateKey(caKeyBlock.Bytes)
	if err != nil {
		return nil, nil, err
	}

	return caCert, caKey, nil
}

// caIsLegacy reports whether CA.crt was made by an older version: without
// a common name, which browsers show as "unnamed", or without the CA basic
// constraint and certificate signing usage that browsers expect
func caIsLegacy() bool {
	caCert, _, err := loadCA()
	if err != nil {
		return false
	}
	return caCert.Subject.CommonName == "" ||
		!caCert.BasicConstraintsValid || !caCert.IsCA ||
		caCert.KeyUsage&x509.KeyUsageCertSign == 0
}

// retireLegacyCA renames an old-format CA.crt and CA.key to *.legacy, with
// the server certificate it signed, so that EnsureCertificates creates new
// ones. Only call it when no device can rely on the CA yet.
func retireLegacyCA() {
	if !caIsLegacy() {
		return
	}
	for _, path := range []string{caCertPath(), caKeyPath()} {
		if err := os.Rename(path, path+".legacy"); err != nil {
			log.Println("Cannot retire old CA:", err)
			return
		}
	}
	os.Remove(serverCertPath())
	os.Remove(serverKeyPath())
	log.Println("Retired an old-format CA to CA.crt.legacy, a new one will be created")
}

// CAFingerprint returns the SHA-256 fingerprint of CA.crt as colon separated hex
func CAFingerprint() string {
	data, err := os.ReadFile(caCertPath())
	if err != nil {
		return ""
	}
	block, _ := pem.Decode(data)
	if block == nil {
		return ""
	}
	sum := sha256.Sum256(block.Bytes)
	hexParts := make([]string, len(sum))
	for i, b := range sum {
		hexParts[i] = fmt.Sprintf("%02X", b)
	}
	return strings.Join(hexParts, ":")
}

// serverNames returns the DNS names and IP addresses the server certificate
// should cover: localhost, the hostname, every address of this machine and
// the extra addresses from Config.ServerIPs (IPs or host names).
func serverNames() ([]string, []net.IP) {
	dnsSeen := map[string]bool{}
	var dnsNames []string
	addDNS := func(name string) {
		name = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(name), "."))
		if name == "" || dnsSeen[name] {
			return
		}
		dnsSeen[name] = true
		dnsNames = append(dnsNames, name)
	}

	ipSeen := map[string]bool{}
	var ips []net.IP
	addIP := func(ip net.IP) {
		if ip == nil || ip.IsUnspecified() || ip.IsLinkLocalUnicast() || ip.IsMulticast() {
			return
		}
		if ipSeen[ip.String()] {
			return
		}
		ipSeen[ip.String()] = true
		ips = append(ips, ip)
	}

	addDNS("localhost")
	if hostname := GetHostname(); hostname != "" {
		addDNS(hostname)
		if !strings.Contains(hostname, ".") {
			addDNS(hostname + ".local")
		}
	}
	addIP(net.ParseIP("127.0.0.1"))
	addIP(net.ParseIP("::1"))

	// every IPv4 address of this machine (with --net=host in Docker these
	// are the host's addresses too). IPv6 is left to Config.ServerIPs, as
	// temporary privacy addresses rotate and would renew the certificate on
	// every start.
	if addrs, err := net.InterfaceAddrs(); err == nil {
		for _, a := range addrs {
			if ipNet, ok := a.(*net.IPNet); ok && ipNet.IP.To4() != nil {
				addIP(ipNet.IP)
			}
		}
	}

	for _, entry := range strings.Fields(strings.ReplaceAll(Config.ServerIPs, ",", " ")) {
		if ip := net.ParseIP(entry); ip != nil {
			addIP(ip)
		} else if IsValidHostName(entry) {
			addDNS(entry)
		}
	}

	return dnsNames, ips
}

// IsValidHostName reports whether s can be used as a DNS name in the certificate
func IsValidHostName(s string) bool {
	s = strings.TrimSuffix(s, ".")
	if s == "" || len(s) > 253 {
		return false
	}
	for _, label := range strings.Split(s, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, c := range label {
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
	}
	return true
}

func GenerateServerCertificate() error {
	caCert, caPrivKey, err := loadCA()
	if err != nil {
		return err
	}

	// Generate RSA private key for the server
	serverPrivKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return err
	}

	// Firefox refuses a certificate whose issuer and serial number match one
	// it has seen before, so every regenerated certificate needs a new serial.
	serialNumber, err := randomSerial()
	if err != nil {
		return err
	}

	dnsNames, ipAddresses := serverNames()

	hostname := GetHostname()
	if hostname == "" {
		hostname = "localhost"
	}

	serverCertTemplate := x509.Certificate{
		SerialNumber: serialNumber,
		Subject: pkix.Name{
			CommonName:   hostname,
			Organization: []string{"PeerSwap Web UI"},
		},
		NotBefore:   time.Now().Add(-time.Hour),
		NotAfter:    time.Now().Add(serverCertValidity),
		KeyUsage:    x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:    dnsNames,
		IPAddresses: ipAddresses,
	}

	// Sign the server certificate with the CA's private key
	serverCertDER, err := x509.CreateCertificate(rand.Reader, &serverCertTemplate, caCert, &serverPrivKey.PublicKey, caPrivKey)
	if err != nil {
		return err
	}

	if err := writePEM(serverKeyPath(), "PRIVATE KEY", x509.MarshalPKCS1PrivateKey(serverPrivKey), 0600); err != nil {
		return err
	}
	if err := writePEM(serverCertPath(), "CERTIFICATE", serverCertDER, 0644); err != nil {
		return err
	}

	Save()

	log.Println("Generated new server.crt and server.key for", strings.Join(append(dnsNames, ipStrings(ipAddresses)...), " "))

	return nil
}

func ipStrings(ips []net.IP) []string {
	s := make([]string, len(ips))
	for i, ip := range ips {
		s[i] = ip.String()
	}
	return s
}

func loadServerCert() (*x509.Certificate, error) {
	data, err := os.ReadFile(serverCertPath())
	if err != nil {
		return nil, err
	}
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, errors.New("cannot decode server.crt")
	}
	return x509.ParseCertificate(block.Bytes)
}

// serverCertNeedsRenewal reports why server.crt must be generated again, or
// "" when it is fine.
func serverCertNeedsRenewal() string {
	cert, err := loadServerCert()
	if err != nil {
		return "missing"
	}
	if _, err := os.Stat(serverKeyPath()); err != nil {
		return "key missing"
	}

	caCert, _, err := loadCA()
	if err != nil {
		return "cannot load CA"
	}
	if err := cert.CheckSignatureFrom(caCert); err != nil {
		return "not signed by the current CA"
	}

	if time.Until(cert.NotAfter) < serverCertRenewBefore {
		return "expiring"
	}
	if cert.NotAfter.Sub(cert.NotBefore) > 825*24*time.Hour {
		return "validity too long for Apple devices"
	}
	hasServerAuth := false
	for _, eku := range cert.ExtKeyUsage {
		if eku == x509.ExtKeyUsageServerAuth {
			hasServerAuth = true
		}
	}
	if !hasServerAuth {
		return "no serverAuth usage"
	}

	dnsNames, ips := serverNames()
	for _, name := range dnsNames {
		if cert.VerifyHostname(name) != nil {
			return "does not cover " + name
		}
	}
	for _, ip := range ips {
		if cert.VerifyHostname(ip.String()) != nil {
			return "does not cover " + ip.String()
		}
	}

	return ""
}

// EnsureCertificates creates CA.crt if missing and (re)generates server.crt
// when it is missing, expiring, in an outdated format or does not cover all
// current addresses of this machine. An existing CA is never replaced, since
// users have installed it on their devices.
func EnsureCertificates() error {
	if _, err := os.Stat(caCertPath()); err != nil {
		if err := GenerateCA(); err != nil {
			return err
		}
	}

	if reason := serverCertNeedsRenewal(); reason != "" {
		log.Println("Server certificate:", reason)
		return GenerateServerCertificate()
	}

	return nil
}

// ServerCertCovers reports whether the current server.crt is valid for host
// (a DNS name or an IP address, without port)
func ServerCertCovers(host string) bool {
	cert, err := loadServerCert()
	if err != nil {
		return false
	}
	return cert.VerifyHostname(host) == nil
}

// AddServerAddress adds host to Config.ServerIPs if it is a valid IP
// address or host name that is not there yet. Returns true when added.
func AddServerAddress(host string) bool {
	host = strings.TrimSpace(host)
	if net.ParseIP(host) == nil && !IsValidHostName(host) {
		return false
	}
	for _, entry := range strings.Fields(Config.ServerIPs) {
		if strings.EqualFold(entry, host) {
			return false
		}
	}
	Config.ServerIPs = strings.TrimSpace(Config.ServerIPs + " " + host)
	return true
}

func GenerateClientCertificate(password string) error {
	caCert, caKey, err := loadCA()
	if err != nil {
		return err
	}

	// Generate RSA private key
	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return err
	}

	serialNumber, err := randomSerial()
	if err != nil {
		return err
	}

	certTemplate := x509.Certificate{
		SerialNumber: serialNumber,
		Subject: pkix.Name{
			CommonName:   "PSWeb Client",
			Organization: []string{"PSWeb Client"},
		},
		NotBefore: time.Now().Add(-time.Hour),
		NotAfter:  time.Now().AddDate(10, 0, 0), // Valid for 10 years

		KeyUsage:              x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
	}

	// Create client certificate
	clientCertBytes, err := x509.CreateCertificate(rand.Reader, &certTemplate, caCert, &privateKey.PublicKey, caKey)
	if err != nil {
		return err
	}

	// Export the certificate and key to PKCS#12
	p12Data, err := pkcs12.Modern.Encode(privateKey, &x509.Certificate{
		Raw: clientCertBytes,
	}, []*x509.Certificate{caCert}, password)
	if err != nil {
		return err
	}

	err = os.WriteFile(filepath.Join(Config.DataDir, "client.p12"), p12Data, 0600)
	if err != nil {
		return err
	}

	log.Println("Generated new client.p12")

	return nil
}

const charset = "abcdefghijkmnopqrstuvwxyzABCDEFGHJKLMNPQRSTUVWXYZ23456789"

// GeneratePassword generates a random password of a given length
func GeneratePassword(length int) (string, error) {
	password := make([]byte, length)
	charsetLength := big.NewInt(int64(len(charset)))

	for i := range password {
		randomIndex, err := rand.Int(rand.Reader, charsetLength)
		if err != nil {
			return "", err
		}
		password[i] = charset[randomIndex.Int64()]
	}

	return string(password), nil
}
