# Security Protocol

PeerSwap Web UI serves its pages over TLS (HTTPS) by default. On first start it creates a self-signed root "Certificate Authority" CA.crt in the config folder and uses it to sign server.crt. The server certificate is valid for 800 days, as Apple devices refuse longer ones, and is renewed automatically before it expires or when the addresses of the machine change. The CA is kept, so devices that trust it keep working.

The plain HTTP port serves only a page to download CA.crt and install it, with its SHA-256 fingerprint, which is also written to psweb.log and shown on the Config page. Compare the fingerprints before trusting the certificate: a page served over plain HTTP can be altered by anyone on the network path.

The client authenticates with a password by default. It is generated on first start and shown once, over HTTPS, to the first visitor, who must log in with it to continue. Until then the UI had no password at all, as before HTTPS was enabled by default, so nobody gains access they did not have. The password is stored in pswebconfig.json (readable by its owner only) and never written to the log. A session browser cookie keeps the authentication for 7 days. Warning: without the CA certificate installed on the user device the browser will display warnings that the server cannot be trusted. This is because a MITM attack is possible, where another server pretends to be PeerSwap Web UI to phish the password. Always install the CA certificate before entering the password.

For mutual TLS (mTLS), a client certificate client.p12 can be generated instead on the /ca page, which then switches from password to client certificate authentication. It is then installed on the client devices along with CA.crt, and without it the server answers nothing but the CA download and the trust check of the HTTP page. No third party can eavesdrop or use the server.

## Privacy Disclosure

There is no centralized server. PeerSwap Web UI does not share your private data with the contributors nor send them any donations. The software, however, may utilize API endpoints of github.com, mempool.space, telegram.org and/or getblock.io to send and receive certain information. You can avoid leaking your IP address to these websites by specifying a Tor proxy on the Configuration page. You may also provide URL of a locally installed Mempool server.

Getblock runs a publicly available Bitcoin Core server. It is used as a fallback when your local installation is not accessible via API or is not configured to facilitate Liquid peg-ins. The default account is anonymous, but some contributors may have access to monitor aggregate usage statistics. You may opt out by registering your own free account at getblock.io and providing its endpoint, or by running your suitably configured Bitcoin Core locally.

BTC and L-BTC on-chain balances are advertised to direct peers only to the extent they can be discovered by brute force. Peer can attempt smaller and smaller size swap-outs until one works, resulting in many annoying failed swaps in the history. They cannot do swaps larger than their local channel balances or smaller than 100k sats. To mirror that, your advertised balance will be capped at your remote channel balance and rounded down to 0 if below 100k. This way you will not disclose more than what is potentially discoverable. Advertising balances does not reduce your privacy and is therefore enabled by default (but can be disabled).

## Reporting Vulnerability

If you discover a vulnerability, please report it via [email](mailto:psweb.reprise336@passinbox.com).

Sensitive information can be encrypted with this [PGP key](https://gist.github.com/Impa10r/33b09271ac8ae3f1545cf78318369810) (fingerprint FDD6 C5A6 EAD5 F4F2 3404  27FB 770B CCFB 70F3 133D).
