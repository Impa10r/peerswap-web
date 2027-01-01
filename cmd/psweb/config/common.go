package config

import (
	"encoding/json"
	"log"
	"os"
	"path/filepath"
)

type Configuration struct {
	AllowSwapRequests       bool
	RpcHost                 string
	ListenPort              string
	ColorScheme             string
	BitcoinApi              string // for bitcoin tx links
	LiquidApi               string // for liquid tx links
	NodeApi                 string // for node links
	MaxHistory              uint
	DataDir                 string
	ElementsUser            string
	ElementsPass            string
	BitcoinSwaps            bool
	LiquidEnabled           bool
	Chain                   string
	LocalMempool            string
	ElementsDir             string // what Elements see inside its docker container
	ElementsDirMapped       string // what will be mapped to PeerSwap docker
	ElementsBackupAmount    uint64
	ElementsHost            string
	ElementsPort            string
	ElementsWallet          string
	TelegramToken           string
	TelegramChatId          int64
	PeginClaimScript        string
	PeginTxId               string
	PeginReplacedTxId       string
	PeginAddress            string
	PeginAmount             int64
	PeginFeeRate            float64
	PeginClaimJoin          bool
	LightningDir            string
	BitcoinHost             string
	BitcoinUser             string
	BitcoinPass             string
	ProxyURL                string
	AutoSwapEnabled         bool
	AutoSwapThresholdAmount uint64
	AutoSwapMaxAmount       uint64
	AutoSwapThresholdPPM    uint64
	AutoSwapTargetPct       uint64
	AutoSwapPremiumLimit    int64
	SecureConnection        bool
	ServerIPs               string
	SecurePort              string
	Password                string
	// set once HTTPS has been turned on by default, so that a later choice
	// to disable it is respected
	HTTPSDefaultApplied bool
	// a generated Password the UI shows once, until the user confirms
	// saving it
	ShowGeneratedPassword bool
}

var Config Configuration

// set by LoadPS() when peerswap.conf explicitly configures an Elements RPC port
var ElementsPortConfigured bool

func Load(dataDir string, network string) {

	// env gets priority
	if os.Getenv("NETWORK") != "" {
		network = os.Getenv("NETWORK")
	}

	// Get the current user's information
	currentUser := os.Getenv("USER")

	// load defaults first
	Config.AllowSwapRequests = true
	Config.ColorScheme = "dark" // dark or light
	Config.MaxHistory = 20
	Config.ElementsPass = ""
	Config.BitcoinSwaps = true
	Config.LiquidEnabled = true
	Config.LocalMempool = ""
	Config.ListenPort = "1984"
	Config.ElementsDir = filepath.Join("home", currentUser, ".elements")
	Config.ElementsDirMapped = filepath.Join("home", currentUser, ".elements")
	Config.ElementsWallet = "peerswap"
	Config.ElementsHost = "http://127.0.0.1"
	Config.ElementsPort = "7041"

	Config.Chain = network
	Config.NodeApi = "https://amboss.space/node"
	Config.BitcoinApi = "https://mempool.space"
	Config.LiquidApi = "https://liquid.network"
	Config.AutoSwapThresholdAmount = 2_000_000
	Config.AutoSwapMaxAmount = 10_000_000
	Config.AutoSwapThresholdPPM = 300
	Config.AutoSwapTargetPct = 70
	Config.SecureConnection = false
	Config.SecurePort = "1985"

	if network != "mainnet" && network != "bitcoin" {
		Config.NodeApi = "https://mempool.space/" + network + "/lightning/node"
		Config.BitcoinApi = "https://mempool.space/" + network
		Config.LiquidApi = "https://liquid.network/testnet"
		Config.ElementsPort = "7039"
	}

	// environment values take priority
	if os.Getenv("ELEMENTS_FOLDER") != "" {
		Config.ElementsDir = os.Getenv("ELEMENTS_FOLDER")
	}

	if os.Getenv("ELEMENTS_FOLDER_MAPPED") != "" {
		Config.ElementsDirMapped = os.Getenv("ELEMENTS_FOLDER_MAPPED")
	}

	if os.Getenv("ELEMENTS_PORT") != "" {
		Config.ElementsPort = os.Getenv("ELEMENTS_PORT")
	}

	if os.Getenv("ELEMENTS_HOST") != "" {
		Config.ElementsHost = os.Getenv("ELEMENTS_HOST")
	}

	homeFolder := filepath.Join("/home", currentUser)
	if currentUser == "root" {
		homeFolder = "/root"
	}

	// different defaults for LND and CLN
	loadDefaults(homeFolder, dataDir, network)

	// load config from peerswap.conf
	LoadPS()

	// on first startup, if Elements was never configured (no port in peerswap.conf
	// and no ELEMENTS_PORT env), assume Elements is not installed and default to
	// Bitcoin-only rather than forcing the user through Liquid setup
	if !ElementsPortConfigured && os.Getenv("ELEMENTS_PORT") == "" {
		Config.LiquidEnabled = false
	}

	configFile := filepath.Join(Config.DataDir, "pswebconfig.json")

	fileData, err := os.ReadFile(configFile)
	if err != nil {
		// save defaults in a newly created file
		err = Save()
		if err != nil {
			log.Println("Error creating config file.", err)
		} else {
			log.Println("Config file created in", Config.DataDir)
		}
	} else {
		err = json.Unmarshal(fileData, &Config)
		if err != nil {
			log.Println("Error unmarshalling config file. Using defaults.")
		}
	}

	// on the first start without pswebconfig.json there will be no elements user and password
	if Config.ElementsPass == "" || Config.ElementsUser == "" {
		// check in peerswap.conf
		getElementsCredentials()

		// check if they were passed as env
		if Config.ElementsUser == "" && os.Getenv("ELEMENTS_USER") != "" {
			Config.ElementsUser = os.Getenv("ELEMENTS_USER")
		}
		if Config.ElementsPass == "" && os.Getenv("ELEMENTS_PASS") != "" {
			Config.ElementsPass = os.Getenv("ELEMENTS_PASS")
		}
		// save changes
		Save()
	}

	// if ElementPass is still empty, this will create temporary peerswap.conf with Liquid disabled
	SavePS()
}

// HTTPSPossible is false where TLS is terminated elsewhere (Umbrel sets
// NO_HTTPS, its app proxy serves the UI over its own connection)
func HTTPSPossible() bool {
	return os.Getenv("NO_HTTPS") == ""
}

// ApplyHTTPSDefault turns HTTPS on once for every install, new or upgraded,
// with a generated login password. Installs that already use HTTPS keep
// their authentication (client certificate or password). Returns the
// generated password, or "" when none was generated.
func ApplyHTTPSDefault() string {
	// HTTPS without a password: an install that used client certificates,
	// which are no longer supported, or a password cleared by hand
	if Config.SecureConnection && Config.Password == "" && HTTPSPossible() {
		password, err := GeneratePassword(12)
		if err != nil {
			log.Println("Cannot generate password:", err)
			return ""
		}
		Config.Password = password
		Config.ShowGeneratedPassword = true
		Config.HTTPSDefaultApplied = true
		Save()
		return password
	}

	if Config.HTTPSDefaultApplied || !HTTPSPossible() {
		return ""
	}

	generated := ""
	if !Config.SecureConnection {
		Config.SecureConnection = true
		// HTTPS shares the HTTP port. Installs that already used HTTPS keep
		// their separate port, which their bookmarks point to.
		Config.SecurePort = Config.ListenPort
		// HTTPS was not in use, so no device relies on an existing CA yet:
		// replace one from an older version, which browsers show unnamed
		// and may not accept as an authority
		retireLegacyCA()
		if Config.Password == "" {
			password, err := GeneratePassword(12)
			if err != nil {
				log.Println("Cannot generate password, HTTPS stays off:", err)
				Config.SecureConnection = false
				return ""
			}
			Config.Password = password
			Config.ShowGeneratedPassword = true
			generated = password
		}
	}

	Config.HTTPSDefaultApplied = true
	Save()
	return generated
}

// saves PS Web config to pswebconfig.json
func Save() error {
	jsonData, err := json.MarshalIndent(Config, "", "  ")
	if err != nil {
		log.Println("Error saving config file:", err)
		return err
	}
	filename := filepath.Join(Config.DataDir, "pswebconfig.json")
	// holds the login password and RPC credentials
	err = os.WriteFile(filename, jsonData, 0600)
	if err != nil {
		log.Println("Error saving config file:", err)
		return err
	}
	return nil
}

// fallback for Bitcoin Core API if local is unreachable
func GetBlockIoHost() string {
	if Config.Chain == "mainnet" {
		return "https://go.getblock.io/6f4b1867b4324698936d8d18ea99a245"
	} else {
		return "https://go.getblock.io/6bf5fea3b5344c43a061fd295f613be4"
	}
}

// returns hostname of the machine or host if passed via Env
func GetHostname() string {
	// Get the hostname of the machine
	hostname, _ := os.Hostname()

	// Env takes priority
	if os.Getenv("HOSTNAME") != "" {
		hostname = os.Getenv("HOSTNAME")
	}

	return hostname
}
