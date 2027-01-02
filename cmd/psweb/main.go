package main

import (
	"crypto/tls"
	"embed"
	"fmt"
	"html"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"text/template"
	"time"

	"peerswap-web/cmd/psweb/bitcoin"
	"peerswap-web/cmd/psweb/config"
	"peerswap-web/cmd/psweb/db"
	"peerswap-web/cmd/psweb/internet"
	"peerswap-web/cmd/psweb/liquid"
	"peerswap-web/cmd/psweb/ln"
	"peerswap-web/cmd/psweb/ps"
	"peerswap-web/cmd/psweb/safemap"

	"github.com/elementsproject/peerswap/peerswaprpc"
	"github.com/gorilla/mux"
	"github.com/gorilla/sessions"
)

const (
	// App VERSION tag
	VERSION = "v7.0.4"
	// Unusable BTC balance
	ANCHOR_RESERVE = 25_000
	// assume creatediscountct=1 for mainnet in elements.conf
	ELEMENTS_DISCOUNTED_VSIZE_VERSION = 230203
	ELEMENTS_REDUCED_DUST_VERSION     = 230207
	// opening tx sizes for fee estimates
	OPENING_TX_SIZE_BTC             = 350
	OPENING_TX_SIZE_LBTC            = 3000
	OPENING_TX_SIZE_LBTC_DISCOUNTED = 750
)

type AutoSwapParams struct {
	PeerAlias      string
	PeerId         string
	ChannelId      uint64
	Amount         uint64
	RoutingPpm     uint64
	PremiumRatePpm int64
}

var (
	aliasCache = safemap.New[string, string]()
	// when an alias lookup last failed, so pages don't wait on it again
	aliasMisses = safemap.New[string, time.Time]()
	templates   = template.New("")
	//go:embed static/*
	staticFiles embed.FS
	//go:embed templates/*.gohtml
	tplFolder     embed.FS
	logFile       *os.File
	latestVersion = VERSION
	// Bitcoin sat/vB from mempool.space
	mempoolFeeRate = float64(0)
	// onchain realized transaction costs
	txFee = make(map[string]int64)
	// Key used for cookie encryption
	store *sessions.CookieStore
	// pending Auto Swap Id to check the state later
	autoSwapId string
	// store peer pub mapped to channel Id
	peerNodeId = make(map[uint64]string)
	// only poll all peers once after peerswap initializes
	initalPollComplete = false
	// wait for elements to start
	elementsHasStarted = false
	// identifies if this version of Elements Core supports discounted vSize
	hasDiscountedvSize        = false
	discountedvSizeIdentified = false
	SwapLbtcDustReserve       = 1_200
	// asset id for L-BTC
	elementsBitcoinId = ""
	// required maturity for peg-in funding tx
	peginBlocks = uint32(102)
	// wait for lighting to sync
	lightningHasStarted = false
	// debug flag
	debug = os.Getenv("DEBUG") == "1"
)

func start() {

	if password := config.ApplyHTTPSDefault(); password != "" {
		log.Println("HTTPS enabled with a generated login password. PSWeb shows it once on the first visit over HTTPS, and it is stored as Password in", filepath.Join(config.Config.DataDir, "pswebconfig.json"))
	}

	if config.Config.SecureConnection {
		if err := config.EnsureCertificates(); err != nil {
			log.Fatalln("Cannot create TLS certificates:", err)
		}
		log.Println("Root CA SHA-256 fingerprint:", config.CAFingerprint())
	}

	if config.Config.SecureConnection && config.Config.Password != "" {
		key, err := config.SessionKey()
		if err != nil {
			log.Panicln("Cannot create the session key:", err)
		}
		store = sessions.NewCookieStore(key)
	}

	if config.Config.Chain != "mainnet" {
		// allow faster pegin on test chains
		peginBlocks = 10
	}

	// Load persisted data from database
	ln.LoadDB()
	db.Load("Peers", "NodeId", &peerNodeId)
	db.Load("Swaps", "txFee", &txFee)

	// Get all HTML template files from the embedded filesystem
	templateFiles, err := tplFolder.ReadDir("templates")
	if err != nil {
		log.Fatal(err)
	}

	// Store template names
	var templateNames []string
	for _, file := range templateFiles {
		if !file.IsDir() && filepath.Ext(file.Name()) == ".gohtml" {
			templateNames = append(templateNames, filepath.Join("templates", file.Name()))
		}
	}

	// Parse all template files in the templates directory
	templates = template.Must(templates.
		Funcs(template.FuncMap{
			"sats": toSats,
			"u":    toUint,
			"fmt":  formatWithThousandSeparators,
			"fs":   formatSigned,
			"ff":   formatFloat,
			"m":    toMil,
			"last": last,
		}).
		ParseFS(tplFolder, templateNames...))

	// create an embedded Filesystem
	var staticFS = http.FS(staticFiles)
	fs := http.FileServer(staticFS)

	r := mux.NewRouter()

	// Serve static files
	r.PathPrefix("/static/").Handler(fs)

	// Serve templates
	r.HandleFunc("/", indexHandler)
	r.HandleFunc("/swap", swapHandler)
	r.HandleFunc("/peer", peerHandler)
	r.HandleFunc("/submit", submitHandler)
	r.HandleFunc("/save", saveConfigHandler)
	r.HandleFunc("/config", configHandler)
	r.HandleFunc("/stop", stopHandler)
	r.HandleFunc("/update", updateHandler)
	r.HandleFunc("/liquid", liquidHandler)
	r.HandleFunc("/loading", loadingHandler)
	r.HandleFunc("/log", logHandler)
	r.HandleFunc("/logapi", logApiHandler)
	r.HandleFunc("/backup", backupHandler)
	r.HandleFunc("/bitcoin", bitcoinHandler)
	r.HandleFunc("/pegin", peginHandler)
	r.HandleFunc("/bumpfee", bumpfeeHandler)
	r.HandleFunc("/premiums", globalPremiumsHandler)
	r.HandleFunc("/login", loginHandler)
	r.HandleFunc("/savepassword", savePasswordHandler)
	r.HandleFunc("/logout", logoutHandler)
	r.HandleFunc("/downloadca", downloadCaHandler)
	r.HandleFunc("/af", afHandler)

	r.HandleFunc(tlsCheckPath, tlsCheckHandler)

	if config.Config.SecureConnection {
		// Plain HTTP only helps the browser trust the CA and moves it to HTTPS
		httpMux := http.NewServeMux()
		httpMux.Handle("/static/", fs)
		httpMux.HandleFunc("/downloadca", downloadCaHandler)
		httpMux.HandleFunc("/", trustCaHandler)
		httpServer := &http.Server{Handler: httpMux, ErrorLog: NewMuteLogger()}
		httpsServer := newHTTPSServer(authMiddleware(r))

		if config.Config.SecurePort == config.Config.ListenPort {
			// one port for both: each connection goes to HTTPS or HTTP by
			// its first byte
			tlsL, plainL, err := listenSharedPort(":" + config.Config.ListenPort)
			if err != nil {
				log.Fatalf("Failed to listen on port %s: %v\n", config.Config.ListenPort, err)
			}
			go func() {
				if err := httpsServer.ServeTLS(tlsL, "", ""); err != nil {
					log.Fatalf("Failed to start HTTPS server: %v\n", err)
				}
			}()
			go func() {
				if err := httpServer.Serve(plainL); err != nil {
					log.Fatalf("Failed to start HTTP server: %v\n", err)
				}
			}()
			log.Println("Listening HTTPS and HTTP (to help install the CA certificate) on port " + config.Config.ListenPort)
		} else {
			httpServer.Addr = ":" + config.Config.ListenPort
			go func() {
				if err := httpServer.ListenAndServe(); err != nil {
					log.Fatalf("Failed to start HTTP server: %v\n", err)
				}
			}()
			log.Println("Listening on http://localhost:" + config.Config.ListenPort + " to help install the CA certificate")

			httpsServer.Addr = ":" + config.Config.SecurePort
			go func() {
				if err := httpsServer.ListenAndServeTLS("", ""); err != nil {
					log.Fatalf("Failed to start HTTPS server: %v\n", err)
				}
			}()
			log.Println("Listening HTTPS on port " + config.Config.SecurePort)
		}
	} else {
		// Start HTTP server
		http.Handle("/", authMiddleware(r))
		go func() {
			if err := http.ListenAndServe(":"+config.Config.ListenPort, nil); err != nil {
				log.Fatal(err)
			}
		}()
		log.Println("Listening on http://localhost:" + config.Config.ListenPort)
	}

	// Start timer to run every minute
	go startTimer()
}

// the server certificate, swapped in place when it is regenerated
var (
	serverCert   *tls.Certificate
	serverCertMu sync.RWMutex
)

// ReloadServerCertificate loads server.crt and server.key from disk, so that
// new TLS connections use them without a restart
func ReloadServerCertificate() error {
	certFile, keyFile := config.ServerCertFiles()
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return err
	}
	serverCertMu.Lock()
	serverCert = &cert
	serverCertMu.Unlock()
	return nil
}

// newHTTPSServer returns the HTTPS server, with certificates in its TLSConfig
func newHTTPSServer(handler http.Handler) *http.Server {
	if err := ReloadServerCertificate(); err != nil {
		log.Fatalf("Failed to load server certificate: %v", err)
	}

	// Configure TLS settings
	tlsConfig := &tls.Config{
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			serverCertMu.RLock()
			defer serverCertMu.RUnlock()
			return serverCert, nil
		},
		// authentication is by password, never by client certificate
		ClientAuth: tls.NoClientCert,
		MinVersion: tls.VersionTLS12, // Force TLS 1.2 or higher
	}

	return &http.Server{
		Handler:   handler,
		TLSConfig: tlsConfig,
		// Assign the mute logger to prevent log spamming
		ErrorLog: NewMuteLogger(),
	}
}

func redirectWithError(w http.ResponseWriter, r *http.Request, redirectUrl string, err error) {
	t := fmt.Sprint(err)
	// translate common errors into plain English
	switch {
	case strings.HasPrefix(t, "rpc error: code = Unavailable desc = connection error"):
		t = "Peerswapd has not started listening yet"
		redirectUrl = "/loading?" // show progress bar and log
	case strings.HasPrefix(t, "-1:peerswap is still in the process of starting up"):
		t = "Peerswap is still in the process of starting up"
		redirectUrl = "/log?log=cln.log&"
	case strings.HasPrefix(t, "Unable to dial socket"):
		t = "Lightningd has not started listening yet"
		redirectUrl = "/log?log=cln.log&"
	case strings.HasPrefix(t, "-32601:Unknown command 'peerswap-"):
		t = "Peerswap plugin is not running"
		redirectUrl = "/log?log=cln.log&"
	case strings.HasPrefix(t, "rpc error: code = "):
		i := strings.Index(t, "desc =")
		if i > 0 {
			t = t[i+7:]
		}
	}
	// display the error to the web page header
	msg := url.QueryEscape(strings.ReplaceAll(t, `"`, `'`))
	http.Redirect(w, r, redirectUrl+"err="+msg, http.StatusSeeOther)
}

func startTimer() {
	// first run immediately
	onTimer()

	// then every minute
	for range time.Tick(time.Minute) {
		onTimer()
	}
}

// tasks that run every minute
func onTimer() {
	// check for updates
	go func() {
		t := internet.GetLatestTag()
		if t != "" {
			latestVersion = t
		}
	}()

	// refresh fee rate
	go func() {
		r := internet.GetFeeRate()
		if r > 0 {
			mempoolFeeRate = math.Round(r)
		}
	}()

	if config.Config.LiquidEnabled && !discountedvSizeIdentified {
		// identify if Elements Core supports CT discounts
		elementsVersion := liquid.GetVersion()
		if elementsVersion > 0 {

			log.Printf("Identified Elements Core v%d", elementsVersion)

			hasDiscountedvSize = elementsVersion >= ELEMENTS_DISCOUNTED_VSIZE_VERSION
			discountedvSizeIdentified = true

			// identify dust reserve
			if elementsVersion >= ELEMENTS_REDUCED_DUST_VERSION {
				SwapLbtcDustReserve = 170
			}

			// find asset id for Bitcoin
			assets, err := liquid.DumpAssetLabels()
			if err == nil {
				elementsBitcoinId = (*assets)["bitcoin"]
			}
		}
	}

	// LND: download and subscribe to invoices, forwards and payments
	// CLN: cache paid and received HTLCs
	if !ln.DownloadAll() {
		// lightning did not start yet
		return
	}

	// Start Telegram bot if not already running
	go telegramStart()

	// skip the first minute after lightning startup so that ps initiates
	if lightningHasStarted {

		// execute auto fees
		ln.ApplyAutoFees()

		// Back up to Telegram if Liquid balance changed
		liquidBackup(false)

		// Check if peg-in can be claimed, initiated or joined
		checkPegin()

		// advertise own balances if enabled
		advertiseBalances()

		// poll peers for their balances and ClaimJoin invites
		pollBalances()

		// see if possible to execute Automatic Liquid Swap In
		if config.Config.AutoSwapEnabled {
			executeAutoSwap()
		}
	} else {
		// run only once when lighting becomes available
		lightningHasStarted = cacheAliases()
	}

}

func liquidBackup(force bool) {
	// skip backup if Liquid is disabled or missing RPC or Telegram credentials
	if !config.Config.LiquidEnabled || config.Config.ElementsPass == "" || config.Config.ElementsUser == "" || chatId == 0 {
		return
	}

	client, cleanup, err := ps.GetClient(config.Config.RpcHost)
	if err != nil {
		return
	}
	defer cleanup()

	res, err := ps.ListActiveSwaps(client)
	if err != nil {
		return
	}

	// do not backup while a swap is pending
	if len(res.GetSwaps()) > 0 && !force {
		return
	}

	res2, err := ps.LiquidGetBalance(client)
	if err != nil {
		return
	}

	// we don't care if some UTXOs may be locked
	satAmount := res2.GetSatAmount()

	// do not backup if the sat amount did not change
	if satAmount == config.Config.ElementsBackupAmount && !force {
		return
	}

	destinationZip, err := liquid.BackupAndZip()
	if err != nil {
		log.Println("Error zipping backup:", err)
		return
	}

	sign := ""
	if satAmount > config.Config.ElementsBackupAmount {
		sign = "+"
	}

	msg := formatWithThousandSeparators(satAmount) + " (" + sign + formatSigned(int64(satAmount)-int64(config.Config.ElementsBackupAmount)) + ")"

	err = telegramSendFile(config.Config.DataDir, destinationZip, msg)
	if err != nil {
		log.Println("Error sending zip:", err)
		return
	}

	// Delete zip archive
	err = os.Remove(filepath.Join(config.Config.DataDir, destinationZip))
	if err != nil {
		log.Println("Error deleting zip file:", err)
	}

	// save the last wallet amount
	config.Config.ElementsBackupAmount = satAmount
	config.Save()
}

func setLogging(logFileName string) (func(), error) {
	var err error
	// Open log file in append mode, create if it doesn't exist
	logFile, err = os.OpenFile(logFileName, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		return nil, err
	}

	if ln.IMPLEMENTATION == "LND" {
		// Set log output to both file and standard output
		log.SetOutput(io.MultiWriter(os.Stdout, logFile))
	} else { // only to PSWeb log file
		log.SetOutput(logFile)
	}

	log.SetFlags(log.Ldate | log.Ltime)
	if debug {
		log.SetFlags(log.Ldate | log.Ltime | log.Lshortfile)
	}

	cleanup := func() {
		if logFile != nil {
			if err := logFile.Close(); err != nil {
				log.Println("Error closing log file:", err)
			}
		}
	}

	// add new line after start up
	log.Printf("------------------START %s-----------------", VERSION)

	return cleanup, nil
}

func findPeerById(peers []*peerswaprpc.PeerSwapPeer, targetId string) *peerswaprpc.PeerSwapPeer {
	for _, p := range peers {
		if p.NodeId == targetId {
			return p
		}
	}
	return nil // Return nil if peer with given ID is not found
}

// converts a list of peers into an HTML table to display
func convertPeersToHTMLTable(
	peers []*peerswaprpc.PeerSwapPeer,
	allowlistedPeers []string,
	suspiciousPeers []string,
	swaps []*peerswaprpc.PrettyPrintSwap,
	outboundFeeRates map[uint64]int64,
	inboundFeeRates map[uint64]int64,
	showAll bool) string {

	type Table struct {
		AvgLocal int
		HtmlBlob string
	}

	// find last swap timestamps per channel
	swapTimestamps := safemap.New[uint64, int64]()

	for _, swap := range swaps {
		ts, ok := swapTimestamps.Read(swap.LndChanId)
		if simplifySwapState(swap.State) == "success" && (!ok || ts < swap.CreatedAt) {
			swapTimestamps.Write(swap.LndChanId, swap.CreatedAt)
		}
	}

	var unsortedTable []Table

	for _, peer := range peers {
		var totalLocal float64
		var totalCapacity float64
		var totalForwardsOut uint64
		var totalForwardsIn uint64
		var totalPayments uint64
		var totalFees uint64
		var rebalanceCost uint64
		var rebalanceAmount uint64

		channelsTable := "<table style=\"table-layout: fixed; width: 100%; margin-bottom: 0.5em;\">"
		sinceLastSwap := "for the previous 6 months"

		// Construct channels data
		for _, channel := range peer.Channels {
			// red background for inactive channels
			bc := "#362929"
			fc := "grey"
			if config.Config.ColorScheme == "light" {
				bc = "#e0dddc"
				fc = "grey"
			}

			if channel.Active {
				// green background for active channels
				bc = "#224725"
				fc = "white"
				if config.Config.ColorScheme == "light" {
					bc = "#e6ffe8"
					fc = "black"
				}
			}

			channelsTable += "<tr style=\"background-color: " + bc + "\"; >"
			channelsTable += feeInputField(peer.NodeId, channel.ChannelId, "outbound", outboundFeeRates[channel.ChannelId], bc, fc, showAll)
			channelsTable += "<td title=\"Local balance: " + formatWithThousandSeparators(channel.LocalBalance) + "\" id=\"scramble\" style=\"padding: 0px; width: 6ch; text-align: center\">"
			channelsTable += toMil(channel.LocalBalance)
			channelsTable += "</td><td style=\"padding: 0px; text-align: center; vertical-align: middle;\">"
			channelsTable += "<a href=\"/peer?id=" + peer.NodeId + "\">"

			local := float64(channel.LocalBalance)
			capacity := float64(channel.LocalBalance + channel.RemoteBalance)
			totalLocal += local
			totalCapacity += capacity
			tooltip := "In the last 6 months"

			// timestamp of the last swap or 6 months horizon
			lastSwapTimestamp := time.Now().AddDate(0, -6, 0).Unix()
			if ts, ok := swapTimestamps.Read(channel.ChannelId); ok && ts > lastSwapTimestamp {
				lastSwapTimestamp = ts
				tooltip = "Since the last swap " + timePassedAgo(time.Unix(lastSwapTimestamp, 0).UTC())
				sinceLastSwap = "since the last swap"
			}

			stats := ln.GetChannelStats(channel.ChannelId, uint64(lastSwapTimestamp))
			totalFees += stats.FeeSat
			outflows := stats.RoutedOut + stats.PaidOut + stats.RebalanceOut
			inflows := stats.RoutedIn + stats.InvoicedIn + stats.RebalanceIn
			totalForwardsOut += stats.RoutedOut
			totalForwardsIn += stats.RoutedIn
			rebalanceCost += stats.RebalanceCost
			rebalanceAmount += stats.RebalanceIn
			totalPayments += stats.PaidOut

			netFlow := float64(int64(inflows) - int64(outflows))

			bluePct := int(local * 100 / capacity)
			greenPct := int(0)
			redPct := int(0)
			previousBlue := bluePct
			previousRed := redPct

			tooltip = fmt.Sprintf("%d", bluePct) + "% local balance\n" + tooltip + ":"
			flowText := ""
			if stats.RoutedIn > 0 {
				flowText += "\nRouted In: +" + formatWithThousandSeparators(stats.RoutedIn)
			}
			if stats.RoutedOut > 0 {
				flowText += "\nRouted Out: -" + formatWithThousandSeparators(stats.RoutedOut)
			}
			if stats.InvoicedIn > 0 {
				flowText += "\nInvoiced In: +" + formatWithThousandSeparators(stats.InvoicedIn)
			}
			if stats.PaidOut > 0 {
				flowText += "\nPaid Out: -" + formatWithThousandSeparators(stats.PaidOut)
			}
			if stats.RebalanceIn > 0 {
				flowText += "\nCirc Rebal In: +" + formatWithThousandSeparators(stats.RebalanceIn)
			}
			if stats.RebalanceOut > 0 {
				flowText += "\nCirc Rebal Out: -" + formatWithThousandSeparators(stats.RebalanceOut)
			}

			if netFlow > 0 {
				greenPct = int(local * 100 / capacity)
				bluePct = int(max(0, local-netFlow) * 100 / capacity)
				previousBlue = greenPct
				flowText += "\nNet Flow: +" + formatWithThousandSeparators(uint64(netFlow))
			}

			if netFlow < 0 {
				bluePct = int(local * 100 / capacity)
				redPct = int((local - netFlow) * 100 / capacity)
				previousRed = bluePct
				flowText += "\nNet Flow: -" + formatWithThousandSeparators(uint64(-netFlow))
			}

			if flowText == "" {
				flowText = "\nNo Flows"
			}

			if stats.FeeSat > 0 {
				flowText += "\nRevenue: +" + formatWithThousandSeparators(stats.FeeSat)
				if stats.RoutedOut > 0 {
					flowText += "\nRevenue PPM: " + formatWithThousandSeparators(stats.FeeSat*1_000_000/stats.RoutedOut)
				}
			}

			if stats.AssistedFeeSat > 0 {
				flowText += "\nAssisted Revenue: +" + formatWithThousandSeparators(stats.AssistedFeeSat)
				if stats.RoutedIn > 0 {
					flowText += "\nAssisted PPM: " + formatWithThousandSeparators(stats.AssistedFeeSat*1_000_000/stats.RoutedIn)
				}
			}

			if stats.RebalanceCost > 0 {
				flowText += "\n\nCirc Rebal Costs: " + formatWithThousandSeparators(stats.RebalanceCost)
				if stats.RebalanceIn > 0 {
					flowText += "\nCirc Rebal PPM: " + formatWithThousandSeparators(stats.RebalanceCost*1_000_000/stats.RebalanceIn)
				}
			}

			tooltip += flowText

			currentProgress := fmt.Sprintf("%d%% 100%%, %d%% 100%%, %d%% 100%%, 100%% 100%%", bluePct, redPct, greenPct)
			previousProgress := fmt.Sprintf("%d%% 100%%, %d%% 100%%, %d%% 100%%, 100%% 100%%", previousBlue, previousRed, greenPct)

			channelsTable += "<div title=\"" + tooltip + "\" class=\"progress\" style=\"background-size: " + currentProgress + ";\" onmouseover=\"this.style.backgroundSize = '" + previousProgress + "';\" onmouseout=\"this.style.backgroundSize = '" + currentProgress + "';\"></div>"
			channelsTable += "</a></td>"
			channelsTable += "<td title=\"Remote balance: " + formatWithThousandSeparators(channel.RemoteBalance) + "\" id=\"scramble\" style=\"padding: 0px; width: 6ch; text-align: center\">"
			channelsTable += toMil(channel.RemoteBalance)
			channelsTable += "</td>"
			channelsTable += feeInputField(peer.NodeId, channel.ChannelId, "inbound", inboundFeeRates[channel.ChannelId], bc, fc, showAll)
			channelsTable += "</tr>"
		}
		channelsTable += "</table>"

		// count total outbound to sort peers later
		pct := int(1000000 * totalLocal / totalCapacity)

		peerTable := "<table style=\"table-layout:fixed; width: 100%\">"
		peerTable += "<tr style=\"border: 1px dotted;\">"
		peerTable += "<td class=\"truncate\" id=\"scramble\" style=\"padding: 0px; padding-left: 1px; float: left; text-align: left; width: 70%;\">"

		// alias is a link to open peer details page
		if len(peer.Channels) > 0 {
			peerTable += "<a href=\"/peer?id=" + peer.NodeId + "\">"
		} else {
			peerTable += "<a href=\"" + config.Config.NodeApi + "/" + peer.NodeId + "\" target=\"_blank\">"
		}

		if stringIsInSlice(peer.NodeId, allowlistedPeers) {
			peerTable += "<span title=\"Peer is whitelisted\">✅&nbsp</span>"
		} else {
			peerTable += "<span title=\"Peer is blacklisted\">⛔&nbsp</span>"
		}

		if stringIsInSlice(peer.NodeId, suspiciousPeers) {
			peerTable += "<span title=\"Peer is marked suspicious\">🕵&nbsp</span>"
		}

		peerTable += "<span title=\"Click for peer details\">" + getNodeAlias(peer.NodeId)
		peerTable += "</span></a>"

		peerTable += "</td><td id=\"scramble\" style=\"padding: 0px; float: center; text-align: center; width:10ch;\">"

		ppmRevenue := uint64(0)
		ppmCost := uint64(0)
		if totalForwardsOut > 0 {
			ppmRevenue = totalFees * 1_000_000 / totalForwardsOut
		}
		if rebalanceAmount > 0 {
			ppmCost = rebalanceCost * 1_000_000 / rebalanceAmount
		}

		peerTable += "<span title=\"Routing revenue " + sinceLastSwap + ". PPM: " + formatWithThousandSeparators(ppmRevenue) + "\">" + formatWithThousandSeparators(totalFees) + "</span>"
		if rebalanceCost > 0 {
			color := "red"
			if config.Config.ColorScheme == "dark" {
				color = "pink"
			}
			peerTable += "<span title=\"Circular rebalancing cost " + sinceLastSwap + ". PPM: " + formatWithThousandSeparators(ppmCost) + "\" style=\"color:" + color + "\"> -" + formatWithThousandSeparators(rebalanceCost) + "</span>"
		}
		peerTable += "</td><td style=\"padding: 0px; padding-right: 1px; float: right; text-align: right; \">"

		if stringIsInSlice("btc", peer.SupportedAssets) {
			peerTable += "<span title=\"BTC swaps enabled\" style=\"color: #FF9900; font-weight: bold;\">₿</span>&nbsp"

			if ptr := ln.BitcoinBalances[peer.NodeId]; ptr != nil {
				btcBalance := ptr.Amount
				tm := timePassedAgo(time.Unix(ptr.TimeStamp, 0).UTC())
				flooredBalance := "<span style=\"color:grey\">0m</span>"
				bal := "<100k"
				if btcBalance >= 100_000 {
					flooredBalance = toMil(btcBalance)
					bal = formatWithThousandSeparators(btcBalance)
				}
				peerTable += "<span title=\"Peer's BTC balance: " + bal + " sats\nLast update: " + tm + "\">" + flooredBalance + "</span>"
			}
		}

		if stringIsInSlice("lbtc", peer.SupportedAssets) {
			peerTable += "<span title=\"L-BTC swaps enabled\">🌊</span>"

			if ptr := ln.LiquidBalances[peer.NodeId]; ptr != nil {
				lbtcBalance := ptr.Amount
				tm := timePassedAgo(time.Unix(ptr.TimeStamp, 0).UTC())
				flooredBalance := "<span style=\"color:grey\">0m</span>"
				bal := "<100k"
				if lbtcBalance >= 100_000 {
					flooredBalance = toMil(lbtcBalance)
					bal = formatWithThousandSeparators(lbtcBalance)
				}
				peerTable += "<span title=\"Peer's L-BTC balance: " + bal + " sats\nLast update: " + tm + "\">" + flooredBalance + "</span>"
			}
		}

		if peer.SwapsAllowed {
			peerTable += "<span title=\"Peer whilelisted us\">✅</span>"
		} else {
			peerTable += "<span title=\"Peer did not whitelist us\">⛔</span>"
		}
		peerTable += "</td></tr></table>"

		unsortedTable = append(unsortedTable, Table{
			AvgLocal: pct,
			HtmlBlob: peerTable + channelsTable,
		})
	}

	// sort the table on AvgLocal field
	sort.Slice(unsortedTable, func(i, j int) bool {
		return unsortedTable[i].AvgLocal < unsortedTable[j].AvgLocal
	})

	table := ""
	for _, t := range unsortedTable {
		table += t.HtmlBlob
	}

	return table
}

// converts a list of non-PS peers into an HTML table to display
func convertOtherPeersToHTMLTable(peers []*peerswaprpc.PeerSwapPeer,
	suspiciousPeers []string,
	outboundFeeRates map[uint64]int64,
	inboundFeeRates map[uint64]int64,
	showAll bool) string {

	type Table struct {
		AvgLocal int
		HtmlBlob string
	}

	var unsortedTable []Table

	// timestamp of 6 months horizon
	lastSwapTimestamp := time.Now().AddDate(0, -6, 0).Unix()

	for _, peer := range peers {
		var totalLocal float64
		var totalCapacity float64
		var totalForwardsOut uint64
		var totalForwardsIn uint64
		var totalPayments uint64
		var totalFees uint64
		var rebalanceCost uint64
		var rebalanceAmount uint64

		channelsTable := "<table style=\"table-layout: fixed; width: 100%; margin-bottom: 0.5em;\">"

		// Construct channels data
		for _, channel := range peer.Channels {
			// red background for inactive channels
			bc := "#362929"
			fc := "grey"
			if config.Config.ColorScheme == "light" {
				bc = "#e0dddc"
				fc = "grey"
			}

			if channel.Active {
				// green background for active channels
				bc = "#224725"
				fc = "white"
				if config.Config.ColorScheme == "light" {
					bc = "#e6ffe8"
					fc = "black"
				}
			}

			channelsTable += "<tr style=\"background-color: " + bc + "\"; >"
			channelsTable += feeInputField(peer.NodeId, channel.ChannelId, "outbound", outboundFeeRates[channel.ChannelId], bc, fc, showAll)
			channelsTable += "<td title=\"Local balance: " + formatWithThousandSeparators(channel.LocalBalance) + "\" id=\"scramble\" style=\"padding: 0px; width: 6ch; text-align: center\">"
			channelsTable += toMil(channel.LocalBalance)
			channelsTable += "</td><td style=\"padding: 0px; text-align: center; vertical-align: middle;\">"
			channelsTable += "<a href=\"/peer?id=" + peer.NodeId + "\">"

			local := float64(channel.LocalBalance)
			capacity := float64(channel.LocalBalance + channel.RemoteBalance)
			totalLocal += local
			totalCapacity += capacity
			tooltip := "In the last 6 months"

			stats := ln.GetChannelStats(channel.ChannelId, uint64(lastSwapTimestamp))
			totalFees += stats.FeeSat
			outflows := stats.RoutedOut + stats.PaidOut + stats.RebalanceOut
			inflows := stats.RoutedIn + stats.InvoicedIn + stats.RebalanceIn
			totalForwardsOut += stats.RoutedOut
			totalForwardsIn += stats.RoutedIn
			totalPayments += stats.PaidOut
			rebalanceCost += stats.RebalanceCost
			rebalanceAmount += stats.RebalanceIn

			netFlow := float64(int64(inflows) - int64(outflows))

			bluePct := int(local * 100 / capacity)
			greenPct := int(0)
			redPct := int(0)
			previousBlue := bluePct
			previousRed := redPct

			tooltip = fmt.Sprintf("%d", bluePct) + "% local balance\n" + tooltip + ":"
			flowText := ""

			if stats.RoutedIn > 0 {
				flowText += "\nRouted In: +" + formatWithThousandSeparators(stats.RoutedIn)
			}
			if stats.RoutedOut > 0 {
				flowText += "\nRouted Out: -" + formatWithThousandSeparators(stats.RoutedOut)
			}
			if stats.InvoicedIn > 0 {
				flowText += "\nInvoiced In: +" + formatWithThousandSeparators(stats.InvoicedIn)
			}
			if stats.PaidOut > 0 {
				flowText += "\nPaid Out: -" + formatWithThousandSeparators(stats.PaidOut)
			}
			if stats.RebalanceIn > 0 {
				flowText += "\nCirc Rebal In: +" + formatWithThousandSeparators(stats.RebalanceIn)
			}
			if stats.RebalanceOut > 0 {
				flowText += "\nCirc Rebal Out: -" + formatWithThousandSeparators(stats.RebalanceOut)
			}

			if netFlow > 0 {
				greenPct = int(local * 100 / capacity)
				bluePct = int(max(0, local-netFlow) * 100 / capacity)
				previousBlue = greenPct
				flowText += "\nNet Flow: +" + formatWithThousandSeparators(uint64(netFlow))
			}

			if netFlow < 0 {
				bluePct = int(local * 100 / capacity)
				redPct = int((local - netFlow) * 100 / capacity)
				previousRed = bluePct
				flowText += "\nNet Flow: -" + formatWithThousandSeparators(uint64(-netFlow))
			}

			if flowText == "" {
				flowText = "\nNo Flows"
			}

			if stats.FeeSat > 0 {
				flowText += "\nRevenue: +" + formatWithThousandSeparators(stats.FeeSat)
				if stats.RoutedOut > 0 {
					flowText += "\nRevenue PPM: " + formatWithThousandSeparators(stats.FeeSat*1_000_000/stats.RoutedOut)
				}
			}

			if stats.AssistedFeeSat > 0 {
				flowText += "\nAssisted Revenue: +" + formatWithThousandSeparators(stats.AssistedFeeSat)
				if stats.RoutedIn > 0 {
					flowText += "\nAssisted PPM: " + formatWithThousandSeparators(stats.AssistedFeeSat*1_000_000/stats.RoutedIn)
				}
			}

			if stats.RebalanceCost > 0 {
				flowText += "\n\nCirc Rebal Costs: " + formatWithThousandSeparators(stats.RebalanceCost)
				if stats.RebalanceIn > 0 {
					flowText += "\nCirc Rebal PPM: " + formatWithThousandSeparators(stats.RebalanceCost*1_000_000/stats.RebalanceIn)
				}
			}

			tooltip += flowText

			currentProgress := fmt.Sprintf("%d%% 100%%, %d%% 100%%, %d%% 100%%, 100%% 100%%", bluePct, redPct, greenPct)
			previousProgress := fmt.Sprintf("%d%% 100%%, %d%% 100%%, %d%% 100%%, 100%% 100%%", previousBlue, previousRed, greenPct)

			channelsTable += "<div title=\"" + tooltip + "\" class=\"progress\" style=\"background-size: " + currentProgress + ";\" onmouseover=\"this.style.backgroundSize = '" + previousProgress + "';\" onmouseout=\"this.style.backgroundSize = '" + currentProgress + "';\"></div>"
			channelsTable += "</a></td>"
			channelsTable += "<td title=\"Remote balance: " + formatWithThousandSeparators(channel.RemoteBalance) + "\" id=\"scramble\" style=\"padding: 0px; width: 6ch; text-align: center\">"
			channelsTable += toMil(channel.RemoteBalance)
			channelsTable += "</td>"
			channelsTable += feeInputField(peer.NodeId, channel.ChannelId, "inbound", inboundFeeRates[channel.ChannelId], bc, fc, showAll)
			channelsTable += "</tr>"
		}
		channelsTable += "</table>"

		// count total outbound to sort peers later
		pct := int(1000000 * totalLocal / totalCapacity)

		peerTable := "<table style=\"table-layout:fixed; width: 100%\">"
		peerTable += "<tr style=\"border: 1px dotted;\">"
		peerTable += "<td class=\"truncate\" id=\"scramble\" style=\"padding: 0px; padding-left: 1px; float: left; text-align: left; width: 70%;\">"

		// PeerSwap ignores the polls of a suspicious peer, so a peer that
		// runs PeerSwap shows up here. Clicking the icon removes the mark.
		if stringIsInSlice(peer.NodeId, suspiciousPeers) {
			peerTable += suspiciousPeerButton(peer.NodeId)
		}

		// alias is a link to open peer details page
		peerTable += "<a href=\"/peer?id=" + peer.NodeId + "\">"

		// peerTable += "<span title=\"Not using PeerSwap\">🙁&nbsp</span>"
		peerTable += "<span title=\"Invite peer to PeerSwap via a direct Keysend message\">" + getNodeAlias(peer.NodeId)
		peerTable += "</span></a>"

		peerTable += "</td><td id=\"scramble\" style=\"padding: 0px; float: center; text-align: center; width:10ch;\">"

		ppmRevenue := uint64(0)
		ppmCost := uint64(0)
		if totalForwardsOut > 0 {
			ppmRevenue = totalFees * 1_000_000 / totalForwardsOut
		}
		peerTable += "<span title=\"Routing revenue for the previous 6 months. PPM: " + formatWithThousandSeparators(ppmRevenue) + "\">" + formatWithThousandSeparators(totalFees) + "</span> "
		if rebalanceAmount > 0 {
			ppmCost = rebalanceCost * 1_000_000 / rebalanceAmount
		}
		if rebalanceCost > 0 {
			color := "red"
			if config.Config.ColorScheme == "dark" {
				color = "pink"
			}
			peerTable += "<span title=\"Circular rebalancing cost in the last 6 months. PPM: " + formatWithThousandSeparators(ppmCost) + "\" style=\"color:" + color + "\"> -" + formatWithThousandSeparators(rebalanceCost) + "</span>"
		}

		peerTable += "</td><td style=\"padding: 0px; padding-right: 1px; float: right; text-align: right; width:10ch;\">"
		peerTable += "<a title=\"Invite peer to PeerSwap via a direct Keysend message\" href=\"/peer?id=" + peer.NodeId + "\">Invite&nbsp</a>"
		peerTable += "</td></tr></table>"

		unsortedTable = append(unsortedTable, Table{
			AvgLocal: pct,
			HtmlBlob: peerTable + channelsTable,
		})
	}

	// sort the table on AvgLocal field
	sort.Slice(unsortedTable, func(i, j int) bool {
		return unsortedTable[i].AvgLocal < unsortedTable[j].AvgLocal
	})

	table := ""
	for _, t := range unsortedTable {
		table += t.HtmlBlob
	}

	return table
}

// converts a list of swaps into an HTML table
// if nodeId, swapState, swapRole != "" then only show swaps for that filter
func convertSwapsToHTMLTable(swaps []*peerswaprpc.PrettyPrintSwap, nodeId string, swapState string, swapRole string, pageToken string, nextPageToken string) string {

	if len(swaps) == 0 {
		return ""
	}

	type Table struct {
		TimeStamp int64
		HtmlBlob  string
	}
	var (
		unsortedTable []Table
		totalAmount   uint64
		totalCost     int64
		persist       = false // new tx costs to persist
	)

	peerKeys := make([]string, 0, len(swaps))
	for _, swap := range swaps {
		peerKeys = append(peerKeys, swap.PeerNodeId)
	}
	prefetchAliases(peerKeys)

	for _, swap := range swaps {
		// filter by node Id
		if nodeId != "" && nodeId != swap.PeerNodeId {
			continue
		}

		// filter by simple swap state
		if swapState != "" && swapState != simplifySwapState(swap.State) {
			continue
		}

		// filter by simple swap state
		if swapRole != "" && swapRole != swap.Role {
			continue
		}

		table := "<tr>"
		table += "<td style=\"width: 30%; text-align: left; padding-bottom: 0.5em;\">"

		tm := timePassedAgo(time.Unix(swap.CreatedAt, 0).UTC())

		// clicking on timestamp will open swap details page
		table += "<a title=\"Open swap details page\" href=\"/swap?id=" + swap.Id + "\">" + tm + "</a> "
		table += "</td><td style=\"text-align: left\">"

		// clicking on swap status will filter swaps with equal status
		state := simplifySwapState(swap.State)
		table += "<a title=\"Filter by state: " + state + "\" href=\"/?id=" + nodeId + "&state=" + simplifySwapState(swap.State) + "&role=" + swapRole + "\">"
		table += visualiseSwapState(swap.State, false) + "&nbsp</a>"
		table += " <span title=\"Swap amount, sats\">" + formatWithThousandSeparators(swap.Amount) + "</span>"

		if state == "success" {
			totalAmount += swap.Amount
		}

		asset := "🌊"
		if swap.Asset == "btc" {
			asset = "<span style=\"color: #FF9900; font-weight: bold;\">₿</span>"
		}

		switch swap.Type + swap.Role {
		case "swap-outsender":
			table += " ⚡&nbsp⇨&nbsp" + asset
		case "swap-insender":
			table += " " + asset + "&nbsp⇨&nbsp⚡"
		case "swap-outreceiver":
			table += " " + asset + "&nbsp⇨&nbsp⚡"
		case "swap-inreceiver":
			table += " ⚡&nbsp⇨&nbsp" + asset
		}

		cost, _, new := swapCost(swap)
		persist = persist || new

		if cost != 0 {
			totalCost += cost
			ppm := cost * 1_000_000 / int64(swap.Amount)
			table += " <span title=\"Swap "

			if cost < 0 {
				table += "profit, sats. PPM: " + formatSigned(-ppm) + "\">+"
			} else {
				table += "cost, sats. PPM: " + formatSigned(ppm) + "\">"
			}
			table += formatSigned(-cost) + "</span>"
		}

		table += "</td><td id=\"scramble\" style=\"overflow-wrap: break-word;\">"

		role := ""
		switch swap.Role {
		case "receiver":
			role = "⇦"
		case "sender":
			role = "⇨"
		}

		// clicking on role will filter this direction only
		table += "<a title=\"Filter by role: " + swap.Role + "\" href=\"/?&id=" + nodeId + "&state=" + swapState + "&role=" + swap.Role + "\">"
		table += " " + role + "&nbsp<a>"

		if nodeId != "" {
			// already filtered, let node links point to peer page
			table += "<a title=\"Open peer details\" href=\"/peer?id=" + swap.PeerNodeId + "\">"

		} else {
			// clicking on node alias will filter its swaps only
			table += "<a title=\"Filter swaps by this peer\" href=\"/?id=" + swap.PeerNodeId + "&state=" + swapState + "&role=" + swapRole + "\">"
		}
		table += getNodeAlias(swap.PeerNodeId)
		table += "</a>"
		table += "</td></tr>"

		unsortedTable = append(unsortedTable, Table{
			TimeStamp: swap.CreatedAt,
			HtmlBlob:  table,
		})
	}

	if persist {
		// save new chain fees to db
		db.Save("Swaps", "txFee", txFee)
	}

	// sort the table on TimeStamp field
	sort.Slice(unsortedTable, func(i, j int) bool {
		return unsortedTable[i].TimeStamp > unsortedTable[j].TimeStamp
	})

	table := "<table style=\"table-layout:fixed; width: 100%\">"
	for _, t := range unsortedTable {
		table += t.HtmlBlob
	}
	table += "</table>"

	if len(swaps) > 1 {
		// show total amount and cost
		ppm := int64(0)
		if totalAmount > 0 {
			ppm = -totalCost * 1_000_000 / int64(totalAmount)
		}

		table += "<p style=\"text-align: center; white-space: nowrap\">Total swapped: " + toMil(totalAmount) + ", "
		table += "P&L: " + formatSigned(-totalCost) + " sats, PPM: " + formatSigned(ppm) + "</p>"
	}

	if pageToken != "" || nextPageToken != "" {
		baseURL := "/?"
		if nodeId != "" {
			baseURL += "id=" + nodeId + "&"
		}
		if swapState != "" {
			baseURL += "state=" + swapState + "&"
		}
		if swapRole != "" {
			baseURL += "role=" + swapRole + "&"
		}

		nav := "<p style=\"text-align: center\">"
		if pageToken != "" {
			offset, _ := strconv.Atoi(pageToken)
			prev := offset - int(config.Config.MaxHistory)
			prevURL := baseURL
			if prev > 0 {
				prevURL += "page=" + strconv.Itoa(prev)
			}
			nav += "<a href=\"" + prevURL + "\">← Newer</a>"
		}
		if pageToken != "" && nextPageToken != "" {
			nav += " &nbsp;&nbsp; "
		}
		if nextPageToken != "" {
			nav += "<a href=\"" + baseURL + "page=" + nextPageToken + "\">Older →</a>"
		}
		nav += "</p>"
		table += nav
	}

	return table
}

// Check Peg-in status
func checkPegin() {
	if !config.Config.LiquidEnabled {
		return
	}

	currentBlockHeight := ln.GetBlockHeight()

	if currentBlockHeight > ln.JoinBlockHeight && ln.MyRole == "none" && ln.ClaimJoinHandler != "" {
		// invitation expired
		ln.ClaimStatus = "No ClaimJoin peg-in is pending"
		log.Println("Invitation expired from", ln.ClaimJoinHandler)

		ln.ClaimJoinHandler = ""
		db.Save("ClaimJoin", "ClaimStatus", ln.ClaimStatus)
		db.Save("ClaimJoin", "ClaimJoinHandler", ln.ClaimJoinHandler)
	}

	if config.Config.PeginTxId == "" {
		// send telegram if received new ClaimJoin invitation
		if peginInvite != ln.ClaimJoinHandler {
			t := "⌚ ClaimJoin invitation has expired"
			if ln.ClaimJoinHandler != "" {
				duration := time.Duration(10*(ln.JoinBlockHeight-currentBlockHeight)) * time.Minute
				timeLimit := time.Now().Add(duration).Format("3:04 PM")
				t = "🧬 Invitation to join a confidential peg-in before " + timeLimit
			}
			if telegramSendMessage(t) {
				peginInvite = ln.ClaimJoinHandler
			}
		}
		return
	}

	if config.Config.PeginTxId == "external" {
		return
	}

	if config.Config.PeginClaimJoin {
		if config.Config.PeginClaimScript == "done" {
			// finish by sending telegram message
			telegramSendMessage("💸 Peg-in complete! Liquid TxId: `" + config.Config.PeginTxId + "`")
			peginInvite = ""
			ln.ClaimJoinHandler = ""
			config.Config.PeginClaimScript = ""
			config.Config.PeginTxId = ""
			config.Config.PeginClaimJoin = false
			config.Save()
			return
		}

		if ln.MyRole != "none" {
			// 10 blocks to wait before switching back to individual claim
			if currentBlockHeight >= ln.ClaimBlockHeight+10 {
				// claim pegin individually
				t := "ClaimJoin expired, falling back to the individual claim"
				log.Println(t)
				telegramSendMessage("🧬 " + t)
				ln.MyRole = "none"
				config.Config.PeginClaimJoin = false
				config.Save()
				ln.EndClaimJoin("", "Reached Claim Block Height")
			} else if currentBlockHeight >= ln.ClaimBlockHeight && ln.MyRole == "initiator" {
				// proceed with
				ln.OnBlock(currentBlockHeight)
			}
			return
		}
	}

	confs, _ := peginConfirmations(config.Config.PeginTxId)
	if confs < 0 && config.Config.PeginReplacedTxId != "" {
		confs, _ = peginConfirmations(config.Config.PeginReplacedTxId)
		if confs > 0 {
			// RBF replacement conflict: the old transaction mined before the new one
			config.Config.PeginTxId = config.Config.PeginReplacedTxId
			config.Config.PeginReplacedTxId = ""
			log.Println("The last RBF failed as previous tx mined earlier, switching to prior txid:", config.Config.PeginTxId)
		}
	}

	if confs > 0 {
		if config.Config.PeginClaimScript == "" {
			// regular BTC withdrawal
			log.Println("BTC withdrawal complete, txId: " + config.Config.PeginTxId)
			telegramSendMessage("💸 BTC withdrawal complete. TxId: `" + config.Config.PeginTxId + "`")
		} else if confs >= int32(peginBlocks) && ln.MyRole == "none" {
			// pegin matured, claim individual peg-in
			failed := false
			proof := ""
			txid := ""
			rawTx, err := bitcoin.GetRawTransaction(config.Config.PeginTxId, nil)
			if err == nil {
				proof, err = bitcoin.GetTxOutProof(config.Config.PeginTxId)
				if err != nil {
					// try again
					time.Sleep(10 * time.Second)
					proof, err = bitcoin.GetTxOutProof(config.Config.PeginTxId)
				}

				if err == nil {
					txid, err = liquid.ClaimPegin(rawTx, proof, config.Config.PeginClaimScript)
					// claimpegin takes long time, allow it to timeout
					if err != nil && err.Error() != "timeout reading data from server" && err.Error() != "-4: Error: The transaction was rejected! Reason given: pegin-already-claimed" {
						failed = true
					}
				} else {
					failed = true
				}
			} else {
				failed = true
			}

			if failed {
				log.Printf("Peg-in claim FAILED! Recover your funds manually with this command line:\n\nelements-cli claimpegin %s %s %s\n", rawTx, proof, config.Config.PeginClaimScript)
				telegramSendMessage("❗ Peg-in claim FAILED! See log for instructions.")
			} else {
				log.Println("Peg-in complete! Liquid TxId:", txid)
				telegramSendMessage("💸 Peg-in complete! Liquid TxId: `" + txid + "`")
			}
		} else {
			if ln.ClaimStatus == "Awaiting funding tx to confirm" {
				// funding tx confirmed
				ln.ClaimStatus = "Funding tx confirmed, awaiting maturity"
				db.Save("ClaimJoin", "ClaimStatus", ln.ClaimStatus)
				telegramSendMessage(ln.ClaimStatus + ", ETA: " + time.Now().Add(time.Hour*17).Format("3:04 PM"))
			}

			if config.Config.PeginClaimJoin {
				if ln.MyRole == "none" {
					claimHeight := currentBlockHeight + peginBlocks - uint32(confs)
					if ln.ClaimJoinHandler == "" {
						// I will coordinate this join
						if ln.InitiateClaimJoin(claimHeight) {
							t := "Sent ClaimJoin invitations"
							log.Println(t + " as " + ln.MyPublicKey())
							telegramSendMessage("🧬 " + t)
							ln.MyRole = "initiator"
							db.Save("ClaimJoin", "MyRole", ln.MyRole)
						}
					} else if currentBlockHeight <= ln.JoinBlockHeight {
						// join by replying to initiator
						if ln.JoinClaimJoin(claimHeight) {
							t := "Applied to join confidential pegin"
							log.Println(t + " " + ln.ClaimJoinHandler + " as " + ln.MyPublicKey())
							telegramSendMessage("🧬 " + t)
						} else {
							log.Println("Failed to apply to ClaimJoin group", ln.ClaimJoinHandler)
						}
					}
				}
			}
			return
		}

		// stop trying after one attempt to claim
		config.Config.PeginTxId = ""
		config.Save()
	}
}

func getNodeAlias(key string) string {
	// search in cache
	alias, exists := aliasCache.Read(key)
	if exists {
		return alias
	}

	if key == "" {
		return "* closed channel *"
	}

	// a node unknown to lightning and mempool a moment ago (long closed,
	// or on a test network) costs a lookup with a timeout every time
	if failed, ok := aliasMisses.Read(key); ok && time.Since(failed) < time.Hour {
		return shortKey(key)
	}

	// try lightning
	alias = ln.GetAlias(key)

	if alias == "" {
		// try mempool
		alias = internet.GetNodeAlias(key)
	}

	if alias == "" || alias == shortKey(key) {
		aliasMisses.Write(key, time.Now())
		return shortKey(key)
	}

	// An alias is 32 bytes chosen by the remote node and psweb renders it with
	// text/template, which does not escape. Escape here, before the cache, so
	// every render site and every cached value is safe.
	alias = html.EscapeString(alias)

	// save to cache if alias was found
	aliasCache.Write(key, alias)

	return alias
}

// shortKey is the first 20 characters of a node key, shown without an alias
func shortKey(key string) string {
	if len(key) > 20 {
		return key[:20]
	}
	return key
}

// prefetchAliases looks up the aliases of these nodes in parallel, so that
// a page of swaps waits for the slowest lookup instead of all of them
func prefetchAliases(keys []string) {
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8)
	seen := make(map[string]bool)
	for _, key := range keys {
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		if _, ok := aliasCache.Read(key); ok {
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(key string) {
			defer func() { <-sem; wg.Done() }()
			getNodeAlias(key)
		}(key)
	}
	wg.Wait()
}

// preemptively load all Aliases in cache
func cacheAliases() bool {
	// Lightning RPC client
	cl, clean, er := ln.GetClient()
	if er != nil {
		return false
	}
	defer clean()

	res, err := ln.ListPeers(cl, "", nil)
	if err != nil {
		return false
	}

	go func() {
		peers := res.GetPeers()
		for _, peer := range peers {
			getNodeAlias(peer.NodeId)
		}
	}()

	go ln.CacheChannelFees()

	return true
}

// Finds a candidate for an automatic swap-in
// The goal is to spend maximum available liquid
// To rebalance a channel with high enough historic fee PPM
func findSwapInCandidate(candidate *AutoSwapParams) error {
	minAmount := config.Config.AutoSwapThresholdAmount - uint64(SwapLbtcDustReserve)
	minPPM := config.Config.AutoSwapThresholdPPM

	client, cleanup, err := ps.GetClient(config.Config.RpcHost)
	if err != nil {
		return err
	}
	defer cleanup()

	res, err := ps.ListPeers(client)
	if err != nil {
		return err
	}
	peers := res.GetPeers()

	res2, err := ps.ListSwaps(client)
	if err != nil {
		return err
	}
	swaps := res2.GetSwaps()

	// find last swap timestamps per channel
	swapTimestamps := make(map[uint64]int64)
	// true if initiated swap out or received swap in
	lastWasSwapOut := make(map[uint64]bool)

	for _, swap := range swaps {
		if simplifySwapState(swap.State) == "success" && swapTimestamps[swap.LndChanId] < swap.CreatedAt {
			swapTimestamps[swap.LndChanId] = swap.CreatedAt
			lastWasSwapOut[swap.LndChanId] = false
			if swap.Asset == "lbtc" && (swap.Type+swap.Role == "swap-outsender" || swap.Type+swap.Role == "swap-inreceiver") {
				lastWasSwapOut[swap.LndChanId] = true
			}
		}
	}

	cl, clean, err := ln.GetClient()
	if err != nil {
		return err
	}
	defer clean()

	for _, peer := range peers {
		// ignore peer with Liquid swaps disabled
		if !peer.SwapsAllowed || !stringIsInSlice("lbtc", peer.SupportedAssets) {
			continue
		}
		// ignore high LBTC swap-in premium
		if peer.PeerPremium.Rates[2].PremiumRatePpm > config.Config.AutoSwapPremiumLimit {
			continue
		}

		for _, channel := range peer.Channels {
			// ignore if there was an opposite peerswap
			if !channel.Active || lastWasSwapOut[channel.ChannelId] {
				continue
			}

			chanInfo := ln.GetChannelInfo(cl, channel.ChannelId, peer.NodeId)
			// find the potential swap amount to bring balance to target
			targetBalance := chanInfo.Capacity * config.Config.AutoSwapTargetPct / 100

			// limit target to 99% of Capacity
			targetBalance = min(targetBalance, chanInfo.Capacity*99/100)

			if targetBalance < channel.LocalBalance {
				continue
			}

			lastSwapTimestamp := time.Now().AddDate(0, -6, 0).Unix()
			if swapTimestamps[channel.ChannelId] > lastSwapTimestamp {
				lastSwapTimestamp = swapTimestamps[channel.ChannelId]
			}

			// only consider sink channels (net routing > 1k)
			stats := ln.GetChannelStats(channel.ChannelId, uint64(lastSwapTimestamp))
			if stats.RoutedOut-stats.RoutedIn <= 1000 {
				continue
			}

			swapAmount := targetBalance - channel.LocalBalance

			// limit to peer's max HTLC setting and remote balance less reserve for LN fee
			swapAmount = min(swapAmount, chanInfo.PeerMaxHtlc, channel.RemoteBalance-1000, config.Config.AutoSwapMaxAmount)

			// only consider channels with enough remote balance
			if swapAmount >= minAmount {
				ppm := uint64(0)
				if stats.RoutedOut > 100_000 { // ignore insignificant volume
					ppm = stats.FeeSat * 1_000_000 / stats.RoutedOut
				}

				// aim to maximize PPM
				// if ppm ties, choose the candidate with larger potential swap amount
				if ppm > minPPM || ppm == minPPM && swapAmount > candidate.Amount {
					// set the candidate's PPM as the new target to beat
					minPPM = ppm
					// save the candidate
					candidate.ChannelId = channel.ChannelId
					candidate.PeerId = peer.NodeId
					candidate.PeerAlias = getNodeAlias(peer.NodeId)
					// set maximum possible amount
					candidate.Amount = swapAmount
					candidate.RoutingPpm = ppm
				}
			}
		}
	}
	return nil
}

func executeAutoSwap() {
	if !config.Config.LiquidEnabled {
		return
	}

	client, cleanup, err := ps.GetClient(config.Config.RpcHost)
	if err != nil {
		return
	}
	defer cleanup()

	res2, err := ps.ListActiveSwaps(client)
	if err != nil {
		return
	}

	activeSwaps := res2.GetSwaps()

	if len(activeSwaps) > 0 {
		// cannot have active swaps pending to initiate auto swap
		return
	}

	if autoSwapId != "" { // means autoswap is pending
		disable := false
		// no active swaps means completed or failed
		// check the state
		res, err := ps.GetSwap(client, autoSwapId)
		if err != nil {
			log.Println("GetSwap:", err)
			// someting is wrong
			disable = true
		} else {
			if res.GetSwap().State == "State_ClaimedPreimage" {
				log.Println("AutoSwap complete")
			} else {
				log.Println("AutoSwap failed")
				// to avoid paying more fees
				disable = true
			}
		}

		if disable {
			// disable auto swap
			config.Config.AutoSwapEnabled = false
			config.Save()
			log.Println("Automatic swap-ins Disabled")
		}

		// stop following
		autoSwapId = ""
		return
	}

	satAmount := getUnlockedLbtcBalance()

	if satAmount < config.Config.AutoSwapThresholdAmount {
		return
	}

	var candidate AutoSwapParams

	if err := findSwapInCandidate(&candidate); err != nil {
		// some error prevented candidate finding
		return
	}

	amount := candidate.Amount

	// no suitable candidates were found
	if amount == 0 {
		return
	}

	amount = min(amount, satAmount-uint64(SwapLbtcDustReserve))

	// execute swap with 0 premium limit
	autoSwapId, err = ps.SwapIn(client, amount, candidate.ChannelId, "lbtc", false, 0)
	if err != nil {
		log.Println("AutoSwap error:", err)
		return
	}

	// Log swap id
	log.Println("Initiated Auto Swap-In, id: "+autoSwapId+", Peer: "+candidate.PeerAlias+", L-BTC Amount: "+formatWithThousandSeparators(amount)+", Channel's PPM: ", formatWithThousandSeparators(candidate.RoutingPpm))

	// Send telegram
	telegramSendMessage("🤖 Initiated Auto Swap-In with " + candidate.PeerAlias + " for " + formatWithThousandSeparators(amount) + " Liquid sats. Channel's PPM: " + formatWithThousandSeparators(candidate.RoutingPpm))
}

// total cost, verbal breakdown, new changes to persist
func swapCost(swap *peerswaprpc.PrettyPrintSwap) (int64, string, bool) {
	if swap == nil {
		return 0, "", false
	}

	fee := int64(0)
	breakdown := ""
	newChanges := false

	if swap.PremiumAmount < 0 {
		fee = -swap.PremiumAmount
		breakdown = fmt.Sprintf("premium paid: %s, ", formatSigned(-swap.PremiumAmount))
	} else if swap.PremiumAmount > 0 {
		fee = -swap.PremiumAmount
		breakdown = fmt.Sprintf("premium received: %s, ", formatSigned(swap.PremiumAmount))
	}

	switch swap.Type + swap.Role {
	case "swap-outsender":
		rebate, exists := ln.SwapRebates[swap.Id]
		if exists {
			breakdown += fmt.Sprintf("rebate paid: %s", formatSigned(rebate))
			fee += rebate
		}
		claim, new := onchainTxFee(swap.Asset, swap.ClaimTxId)
		if claim > 0 {
			newChanges = newChanges || new
			fee += claim
			breakdown += fmt.Sprintf(", claim cost: %s", formatSigned(claim))
		}

	case "swap-outreceiver":
		rebate, exists := ln.SwapRebates[swap.Id]
		if exists {
			fee -= rebate
			breakdown += fmt.Sprintf("rebate received: %s, ", formatSigned(rebate))
		}
		fallthrough

	case "swap-insender":
		chainFee, new := onchainTxFee(swap.Asset, swap.OpeningTxId)
		newChanges = newChanges || new
		fee += chainFee
		breakdown += fmt.Sprintf("opening cost: %s", formatSigned(chainFee))
		if swap.State == "State_ClaimedCoop" || swap.State == "State_ClaimedCsv" {
			claim, new := onchainTxFee(swap.Asset, swap.ClaimTxId)
			if claim > 0 {
				newChanges = newChanges || new
				fee += claim
				breakdown += fmt.Sprintf(", claim cost: %s", formatSigned(claim))
			}
		}

	case "swap-inreceiver":
		chainFee, new := onchainTxFee(swap.Asset, swap.ClaimTxId)
		newChanges = newChanges || new
		fee += chainFee
		breakdown += fmt.Sprintf("claim cost: %s", formatSigned(chainFee))
	}

	return fee, breakdown, newChanges
}

// get tx fee from cache or online
func onchainTxFee(asset, txId string) (int64, bool) {
	if txId == "" {
		return 0, false
	}

	// try cache
	fee, exists := txFee[txId]
	if exists {
		return fee, false
	}

	switch asset {
	case "lbtc":

		var tx liquid.Transaction
		_, err := liquid.GetRawTransaction(txId, &tx)
		if err == nil {
			for _, v := range tx.Fee {
				fee = int64(toSats(v))
			}
		}
		if fee == 0 {
			fee = internet.GetLiquidTxFee(txId)
		}

	case "btc":

		fee = internet.GetBitcoinTxFee(txId)

	}

	save := false
	// save to cache
	if fee > 0 {
		txFee[txId] = fee
		save = true
	}
	return fee, save
}

func showRestartScreen(w http.ResponseWriter, r *http.Request, exit bool) {
	w.Header().Set("Content-Type", "text/html")
	host := strings.Split(r.Host, ":")[0]
	url := fmt.Sprintf("http://%s:%s", host, config.Config.ListenPort)
	if r.TLS != nil {
		url = fmt.Sprintf("https://%s:%s", host, config.Config.SecurePort)
	}

	html := fmt.Sprintf(`
		<!DOCTYPE html>
		<html lang="en">
		<head>
			<meta charset="UTF-8">
			<meta name="viewport" content="width=device-width, initial-scale=1.0">
			<title>Restarting...</title>
			<link rel="stylesheet" href="/static/bulma-%s.min.css">
			<link rel="stylesheet" href="/static/styles.css">
		</head>
		<body>
			<section class="section">
				<div class="container">
					<div class="columns is-centered">
						<div class="column is-4-desktop is-6-tablet is-12-mobile">
							<div class="box has-text-left">
								<p>PeerSwap Web UI is restarting...</p>
								<br>
								<p>Please navigate to <a href="%s">%s</a> to continue.</p>
							</div>
						</div>
					</div>
				</div>
			</section>
		</body>
		</html>`, config.Config.ColorScheme, url, url)

	w.WriteHeader(http.StatusOK)
	fmt.Fprint(w, html)

	// Flush the response writer to ensure the message is sent before shutdown
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}

	// Delay to ensure the message is displayed
	time.Sleep(1 * time.Second)

	if exit {
		log.Println("Restart requested, stopping PSWeb.")
		// assume systemd will restart it
		os.Exit(0)
	}
}

// NoOpWriter is an io.Writer that does nothing.
type NoOpWriter struct{}

// Write discards the data and returns success.
func (NoOpWriter) Write(p []byte) (n int, err error) {
	return len(p), nil
}

// NewMuteLogger creates a logger that discards all log output.
func NewMuteLogger() *log.Logger {
	return log.New(NoOpWriter{}, "", 0)
}

// html snippet to display and update fee PPM
// suspiciousPeerButton returns an icon that removes the suspicious mark of
// a peer after the user confirms it, then reloads the home page.
func suspiciousPeerButton(peerNodeId string) string {
	t := `<form action="/submit" method="post" style="display: inline;" onsubmit="return confirm('Remove the suspicious mark of this peer? PeerSwap will then exchange polls and accept swaps with it again.');">`
	t += `<input type="hidden" name="action" value="unsuspectPeer">`
	t += `<input type="hidden" name="nodeId" value="` + peerNodeId + `">`
	t += `<input type="hidden" name="from" value="home">`
	t += `<button type="submit" title="Peer is marked suspicious, so PeerSwap ignores it.&#10;Click to remove the mark." style="background: none; border: none; padding: 0px; cursor: pointer; font: inherit;">🕵&nbsp</button>`
	t += `</form>`
	return t
}

func feeInputField(peerNodeId string, channelId uint64, direction string, feePerMil int64, backgroundColor string, fontColor string, showAll bool) string {

	channelIdStr := strconv.FormatUint(channelId, 10)
	ppm := strconv.FormatInt(feePerMil, 10)

	// direction: inbound or outbound
	fieldId := strconv.FormatUint(channelId, 10) + "_" + direction
	align := "margin-left: 1px"
	if direction == "inbound" {
		if !ln.HasInboundFees() {
			return `<td style="width: 1ch; padding: 0px;""></td>`
		}
		align = "text-align: right"
	}

	if ln.AutoFeeEnabledAll && ln.AutoFeeEnabled[channelId] {
		align = "text-align: center"
	}

	nextPage := "/?"
	if showAll {
		nextPage += "showall&"
	}

	t := `<td title="` + direction + ` fee PPM" id="scramble" style="width: 6ch; padding: 0px; ` + align + `">`
	// for autofees show link
	if ln.AutoFeeEnabledAll && ln.AutoFeeEnabled[channelId] {
		rates, custom := ln.AutoFeeRatesSummary(channelId)
		if custom {
			rates = "*" + rates
		}

		change := "&nbsp"
		feeLog := ln.LastAutoFeeLog(channelId, direction == "inbound")
		if feeLog != nil {
			rates += "\nLast update " + timePassedAgo(time.Unix(feeLog.TimeStamp, 0))
			rates += "\nFrom " + formatSigned(int64(feeLog.OldRate))
			rates += " to " + formatSigned(int64(feeLog.NewRate))
			if feeLog.TimeStamp > time.Now().Add(-24*time.Hour).Unix() {
				if feeLog.NewRate > feeLog.OldRate {
					if config.Config.ColorScheme == "dark" {
						change = `<span style="color: lightgreen">⬆</span>`
					} else {
						change = `<span style="color: green">⬆</span>`
					}

				} else {
					change = `<span style="color: red">⬇</span>`
				}
			}
		}

		t += "<a title=\"" + direction + " fee PPM\nAuto Fees enabled\nRule: " + rates + "\" href=\"/af?id=" + channelIdStr + "\">" + formatSigned(feePerMil) + "</a>" + change
	} else {
		t += `<form id="` + fieldId + `" autocomplete="off" action="/submit" method="post">`
		t += `<input autocomplete="false" name="hidden" type="text" style="display:none;">`
		t += `<input type="hidden" name="action" value="setFee">`
		t += `<input type="hidden" name="peerNodeId" value="` + peerNodeId + `">`
		t += `<input type="hidden" name="direction" value="` + direction + `">`
		t += `<input type="hidden" name="nextPage" value="` + nextPage + `">`
		t += `<input type="hidden" name="channelId" value="` + channelIdStr + `">`
		t += `<input type="number" style="width: 6ch; text-align: center; background-color: ` + backgroundColor + `; color: ` + fontColor + `" name="feeRate" value="` + ppm + `" onchange="feeSubmitForm('` + fieldId + `')">`
		t += `</form>`
	}

	t += `</td>`

	return t
}

// Template function to check if the element is the last one in the slice
func last(x int, a interface{}) bool {
	return x == len(*(a.(*[]ln.DataPoint)))-1
}

func advertiseBalances() {

	if !config.Config.AllowSwapRequests {
		return
	}

	client, cleanup, err := ps.GetClient(config.Config.RpcHost)
	if err != nil {
		return
	}
	defer cleanup()

	res3, err := ps.ListPeers(client)
	if err != nil {
		return
	}

	cl, clean, er := ln.GetClient()
	if er != nil {
		return
	}
	defer clean()

	bitcoinBalance := uint64(ln.ConfirmedWalletBalance(cl))
	// haircut by anchor reserve
	if bitcoinBalance >= ANCHOR_RESERVE {
		bitcoinBalance -= ANCHOR_RESERVE
	}

	liquidBalance := getUnlockedLbtcBalance()

	// Elements does not permit sending the whole balance, haircut it
	if liquidBalance >= uint64(SwapLbtcDustReserve) {
		liquidBalance -= uint64(SwapLbtcDustReserve)
	}

	cutOff := time.Now().AddDate(0, 0, -1).Unix() - 120

	_, receivable, err := ln.FetchChannelLimits(cl)

	for _, peer := range res3.GetPeers() {
		// find the largest remote balance
		maxBalance := uint64(0)
		if ln.AdvertiseBitcoinBalance || ln.AdvertiseLiquidBalance {
			for _, ch := range peer.Channels {
				maxBalance = max(maxBalance, receivable[ch.ChannelId])
			}
		}

		// refresh balances received over 24 hours + 2 minutes ago
		pollPeer := false
		if ptr := ln.LiquidBalances[peer.NodeId]; ptr != nil {
			if ptr.TimeStamp < cutOff {
				pollPeer = true
				// delete stale information
				delete(ln.LiquidBalances, peer.NodeId)
			}
		}
		if ptr := ln.BitcoinBalances[peer.NodeId]; ptr != nil {
			if ptr.TimeStamp < cutOff {
				pollPeer = true
				// delete stale information
				delete(ln.BitcoinBalances, peer.NodeId)
			}
		}

		if pollPeer {
			ln.SendCustomMessage(peer.NodeId, &ln.Message{
				Version: ln.MESSAGE_VERSION,
				Memo:    "poll",
			})
		}

		if config.Config.LiquidEnabled && ln.AdvertiseLiquidBalance {
			// cap the shown balance to maximum swappable
			showBalance := min(maxBalance, liquidBalance)
			// round down to 0 if below 100k
			if showBalance < 100_000 {
				showBalance = 0
			}
			ptr := ln.SentLiquidBalances[peer.NodeId]
			if ptr != nil {
				// refresh every 24h or on change
				if ptr.Amount == showBalance && ptr.TimeStamp > time.Now().AddDate(0, 0, -1).Unix() {
					continue
				}
			}

			if ln.SendCustomMessage(peer.NodeId, &ln.Message{
				Version: ln.MESSAGE_VERSION,
				Memo:    "balance",
				Asset:   "lbtc",
				Amount:  showBalance,
			}) == nil {
				// save announcement details
				if ptr == nil {
					ln.SentLiquidBalances[peer.NodeId] = new(ln.BalanceInfo)
				}
				ln.SentLiquidBalances[peer.NodeId].Amount = showBalance
				ln.SentLiquidBalances[peer.NodeId].TimeStamp = time.Now().Unix()
			}
		}

		if config.Config.BitcoinSwaps && ln.AdvertiseBitcoinBalance {
			// cap the shown balance to maximum swappable
			showBalance := min(maxBalance, bitcoinBalance)
			// round down to 0 if below 100k
			if showBalance < 100_000 {
				showBalance = 0
			}
			ptr := ln.SentBitcoinBalances[peer.NodeId]
			if ptr != nil {
				// refresh every 24h or on change
				if ptr.Amount == showBalance && ptr.TimeStamp > time.Now().AddDate(0, 0, -1).Unix() {
					continue
				}
			}

			if ln.SendCustomMessage(peer.NodeId, &ln.Message{
				Version: ln.MESSAGE_VERSION,
				Memo:    "balance",
				Asset:   "btc",
				Amount:  showBalance,
			}) == nil {
				// save announcement details
				if ptr == nil {
					ln.SentBitcoinBalances[peer.NodeId] = new(ln.BalanceInfo)
				}
				ln.SentBitcoinBalances[peer.NodeId].Amount = showBalance
				ln.SentBitcoinBalances[peer.NodeId].TimeStamp = time.Now().Unix()
			}
		}
	}
}

func pollBalances() {

	if initalPollComplete {
		return
	}

	client, cleanup, err := ps.GetClient(config.Config.RpcHost)
	if err != nil {
		return
	}
	defer cleanup()

	res, err := ps.ListPeers(client)
	if err != nil {
		return
	}

	for _, peer := range res.GetPeers() {
		if err := ln.SendCustomMessage(peer.NodeId, &ln.Message{
			Version: ln.MESSAGE_VERSION,
			Memo:    "poll",
		}); err == nil {
			initalPollComplete = true
		}
	}

	if initalPollComplete {
		log.Println("Polled peers for balances")
	}
}

// returns spendable Liquid BTC balance
func getUnlockedLbtcBalance() (liquidBalance uint64) {
	if !config.Config.LiquidEnabled {
		return 0
	}
	var utxosLBTC []liquid.UTXO
	// this list excludes locked outputs
	liquid.ListUnspent(&utxosLBTC, elementsBitcoinId)
	for _, utxo := range utxosLBTC {
		liquidBalance += toSats(utxo.Amount)
	}
	return
}
