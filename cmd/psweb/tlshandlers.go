package main

import (
	"crypto/subtle"
	"encoding/json"
	"html"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"peerswap-web/cmd/psweb/config"
)

// an image the plain HTTP page loads over HTTPS: it loads only once the
// browser trusts the CA and the certificate covers the address in use
const tlsCheckPath = "/tlscheck.png"

// file name offered for the CA certificate download
const caDownloadName = "PeerSwap-Web-CA.crt"

// requestHost returns the host name or IP the browser used to reach us,
// without port, or "" when it is not a plain IP address or host name. The
// Host header is chosen by the client, so it is validated before use.
func requestHost(r *http.Request) string {
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	if net.ParseIP(host) != nil || config.IsValidHostName(host) {
		return strings.ToLower(host)
	}
	return ""
}

// httpsURL returns the HTTPS address of the same page on host
func httpsURL(host string, r *http.Request) string {
	u := url.URL{
		Scheme:   "https",
		Host:     net.JoinHostPort(host, config.Config.SecurePort),
		Path:     r.URL.Path,
		RawQuery: r.URL.RawQuery,
	}
	return u.String()
}

// jsString encodes s as a JavaScript string literal, safe inside <script>
func jsString(s string) string {
	b, _ := json.Marshal(s) // escapes <, > and & as \u003c etc.
	return string(b)
}

func tlsCheckHandler(w http.ResponseWriter, r *http.Request) {
	data, err := staticFiles.ReadFile("static/favicon-16x16.png")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "no-store")
	w.Write(data)
}

// trustCaHandler serves every page of the plain HTTP port while HTTPS is on:
// it helps to install the CA certificate, then continues to the same page
// over HTTPS. This is the only thing served without TLS.
func trustCaHandler(w http.ResponseWriter, r *http.Request) {
	host := requestHost(r)
	if host == "" {
		host = "localhost"
	}

	target := httpsURL(host, r)
	checkURL := (&url.URL{
		Scheme: "https",
		Host:   net.JoinHostPort(host, config.Config.SecurePort),
		Path:   tlsCheckPath,
	}).String()

	type Page struct {
		ColorScheme    string
		Fingerprint    string
		Host           string
		HostCovered    bool
		TargetHTML     string
		TargetJS       string
		CheckJS        string
		CADownloadName string
		PasswordAuth   bool
		ShowPassword   bool
	}

	data := Page{
		ColorScheme:    config.Config.ColorScheme,
		Fingerprint:    config.CAFingerprint(),
		Host:           html.EscapeString(host),
		HostCovered:    config.ServerCertCovers(host),
		TargetHTML:     html.EscapeString(target),
		TargetJS:       jsString(target),
		CheckJS:        jsString(checkURL),
		CADownloadName: caDownloadName,
		PasswordAuth:   config.Config.Password != "",
		ShowPassword:   config.Config.ShowGeneratedPassword,
	}

	w.Header().Set("Cache-Control", "no-store")
	executeTemplate(w, "trustca", data)
}

func readCA() ([]byte, error) {
	return os.ReadFile(config.CACertPath())
}

func downloadCaHandler(w http.ResponseWriter, r *http.Request) {
	data, err := readCA()
	if err != nil {
		log.Println("Cannot read CA.crt:", err)
		http.Error(w, "CA certificate not found", http.StatusNotFound)
		return
	}
	// this MIME type makes iOS and Android offer to install the certificate
	w.Header().Set("Content-Type", "application/x-x509-ca-cert")
	w.Header().Set("Content-Disposition", "attachment; filename="+caDownloadName)
	w.Header().Set("Cache-Control", "no-store")
	w.Write(data)
}

// hostNotCovered returns the host of an HTTPS page request when the server
// certificate does not cover it, so the user can be sent to Config to add it
func hostNotCovered(r *http.Request) string {
	if r.TLS == nil || r.Method != http.MethodGet {
		return ""
	}
	// only full page loads, not fetches and images
	if dest := r.Header.Get("Sec-Fetch-Dest"); dest != "" && dest != "document" {
		return ""
	}
	if !strings.Contains(r.Header.Get("Accept"), "text/html") {
		return ""
	}
	host := requestHost(r)
	if host == "" || config.ServerCertCovers(host) {
		return ""
	}
	return host
}

// savePasswordHandler shows a generated login password once, over HTTPS,
// and logs the browser in when the user logs in with it. Until then the
// UI had no password at all, so the first visitor seeing it gains nothing
// they did not have before.
func savePasswordHandler(w http.ResponseWriter, r *http.Request) {
	if !config.Config.ShowGeneratedPassword || config.Config.Password == "" || r.TLS == nil {
		http.Redirect(w, r, "/", http.StatusFound)
		return
	}

	if r.Method == http.MethodPost {
		r.ParseForm()
		// logging in with it shows it was saved, and lets the browser
		// offer to remember it
		if subtle.ConstantTimeCompare([]byte(r.FormValue("password")), []byte(config.Config.Password)) != 1 {
			time.Sleep(time.Second)
			http.Redirect(w, r, "/savepassword?err=That+is+not+the+password+shown+above", http.StatusSeeOther)
			return
		}
		config.Config.ShowGeneratedPassword = false
		if err := config.Save(); err != nil {
			log.Println("Cannot save config:", err)
		}
		log.Println("Logged in with the generated password")
		logIn(w, r)
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}

	errorMessage := ""
	if msg := r.URL.Query().Get("err"); msg == "That is not the password shown above" {
		errorMessage = msg
	}

	type Page struct {
		Authenticated  bool
		ErrorMessage   string
		PopUpMessage   string
		MempoolFeeRate float64
		ColorScheme    string
		Config         config.Configuration
		Password       string
		PasswordJS     string
	}

	data := Page{
		ErrorMessage:   errorMessage,
		MempoolFeeRate: mempoolFeeRate,
		ColorScheme:    config.Config.ColorScheme,
		Config:         config.Config,
		Password:       html.EscapeString(config.Config.Password),
		PasswordJS:     jsString(config.Config.Password),
	}

	w.Header().Set("Cache-Control", "no-store")
	executeTemplate(w, "savepassword", data)
}
