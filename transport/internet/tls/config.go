package tls

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"math"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/xtls/xray-core/common/errors"
	"github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/common/ocsp"
	"github.com/xtls/xray-core/common/platform/filesystem"
	"github.com/xtls/xray-core/common/protocol/tls/cert"
	"github.com/xtls/xray-core/common/task"
	"github.com/xtls/xray-core/transport/internet"
	"golang.org/x/crypto/x509roots/fallback/bundle"
	"golang.org/x/sync/singleflight"
)

var globalSessionCache = tls.NewLRUClientSessionCache(128)

// ParseCertificate converts a cert.Certificate to Certificate.
func ParseCertificate(c *cert.Certificate) *Certificate {
	if c != nil {
		certPEM, keyPEM := c.ToPEM()
		return &Certificate{
			Certificate: certPEM,
			Key:         keyPEM,
		}
	}
	return nil
}

func (c *Config) loadSelfCertPool() (*x509.CertPool, error) {
	root := x509.NewCertPool()
	for _, cert := range c.Certificate {
		if !root.AppendCertsFromPEM(cert.Certificate) {
			return nil, errors.New("failed to append cert")
		}
	}
	return root, nil
}

// BuildCertificates builds a list of TLS certificates from proto definition.
func (c *Config) BuildCertificates() []*tls.Certificate {
	certs := make([]*tls.Certificate, 0, len(c.Certificate))
	for _, entry := range c.Certificate {
		if entry.Usage != Certificate_ENCIPHERMENT {
			continue
		}
		getX509KeyPair := func() *tls.Certificate {
			keyPair, err := tls.X509KeyPair(entry.Certificate, entry.Key)
			if err != nil {
				errors.LogWarningInner(context.Background(), err, "ignoring invalid X509 key pair")
				return nil
			}
			keyPair.Leaf, err = x509.ParseCertificate(keyPair.Certificate[0])
			if err != nil {
				errors.LogWarningInner(context.Background(), err, "ignoring invalid certificate")
				return nil
			}
			return &keyPair
		}
		if keyPair := getX509KeyPair(); keyPair != nil {
			certs = append(certs, keyPair)
		} else {
			continue
		}
		index := len(certs) - 1
		setupOcspTicker(entry, func(isReloaded, isOcspstapling bool) {
			cert := certs[index]
			if isReloaded {
				if newKeyPair := getX509KeyPair(); newKeyPair != nil {
					cert = newKeyPair
				} else {
					return
				}
			}
			if isOcspstapling {
				if newOCSPData, err := ocsp.GetOCSPForCert(cert.Certificate); err != nil {
					errors.LogWarningInner(context.Background(), err, "ignoring invalid OCSP")
				} else if string(newOCSPData) != string(cert.OCSPStaple) {
					cert.OCSPStaple = newOCSPData
				}
			}
			certs[index] = cert
		})
	}
	return certs
}

// BuildClientCertificates builds a list of client TLS certificates from the
// certificate field for mTLS (mutual TLS) authentication.
// It filters certificates with Usage==CLIENT.
func (c *Config) BuildClientCertificates() []*tls.Certificate {
	if len(c.Certificate) == 0 {
		return nil
	}

	certs := make([]*tls.Certificate, 0, len(c.Certificate))

	for _, entry := range c.Certificate {
		if entry.Usage != Certificate_CLIENT {
			continue
		}

		certData := entry.Certificate
		keyData := entry.Key

		if entry.CertificatePath != "" {
			content, err := filesystem.ReadCert(entry.CertificatePath)
			if err != nil {
				errors.LogError(context.Background(), "failed to read client certificate file: ", err)
				continue
			}
			certData = content
		}

		if entry.KeyPath != "" {
			content, err := filesystem.ReadCert(entry.KeyPath)
			if err != nil {
				errors.LogError(context.Background(), "failed to read client key file: ", err)
				continue
			}
			keyData = content
		}

		if len(certData) == 0 {
			certData = entry.Certificate
		}
		if len(keyData) == 0 {
			keyData = entry.Key
		}

		if len(certData) == 0 || len(keyData) == 0 {
			errors.LogWarning(context.Background(), "client certificate and key must be provided together, skipping")
			continue
		}

		keyPair, err := tls.X509KeyPair(certData, keyData)
		if err != nil {
			errors.LogWarningInner(context.Background(), err, "failed to parse client X509 key pair")
			continue
		}

		certs = append(certs, &keyPair)
	}

	if len(certs) == 0 {
		return nil
	}

	return certs
}

func (c *Config) BuildClientAuthority() []*Certificate {
	if len(c.Certificate) == 0 {
		return nil
	}
	certs := make([]*Certificate, 0, len(c.Certificate))
	for _, entry := range c.Certificate {
		if entry.Usage != Certificate_CLIENT_AUTHORITY {
			continue
		}
		if entry.CertificatePath != "" {
			content, err := filesystem.ReadCert(entry.CertificatePath)
			if err != nil {
				errors.LogError(context.Background(), "failed to read client authority certificate file: ", err)
				continue
			}
			entry.Certificate = content
		}
		if entry.KeyPath != "" {
			content, err := filesystem.ReadCert(entry.KeyPath)
			if err != nil {
				errors.LogError(context.Background(), "failed to read client authority key file: ", err)
				continue
			}
			entry.Key = content
		}
		if len(entry.Certificate) == 0 || len(entry.Key) == 0 {
			errors.LogWarning(context.Background(), "client authority certificate and key must be provided together, skipping")
			continue
		}
		certs = append(certs, entry)
	}
	return certs
}

func setupOcspTicker(entry *Certificate, callback func(isReloaded, isOcspstapling bool)) {
	go func() {
		if entry.OneTimeLoading {
			return
		}
		var isOcspstapling bool
		hotReloadCertInterval := uint64(3600)
		if entry.OcspStapling != 0 {
			hotReloadCertInterval = entry.OcspStapling
			isOcspstapling = true
		}
		t := time.NewTicker(time.Duration(hotReloadCertInterval) * time.Second)
		for {
			var isReloaded bool
			if entry.CertificatePath != "" && entry.KeyPath != "" {
				newCert, err := filesystem.ReadCert(entry.CertificatePath)
				if err != nil {
					errors.LogErrorInner(context.Background(), err, "failed to parse certificate")
					return
				}
				newKey, err := filesystem.ReadCert(entry.KeyPath)
				if err != nil {
					errors.LogErrorInner(context.Background(), err, "failed to parse key")
					return
				}
				if string(newCert) != string(entry.Certificate) || string(newKey) != string(entry.Key) {
					entry.Certificate = newCert
					entry.Key = newKey
					isReloaded = true
				}
			}
			callback(isReloaded, isOcspstapling)
			<-t.C
		}
	}()
}

func isCertificateExpired(c *tls.Certificate) bool {
	if c.Leaf == nil && len(c.Certificate) > 0 {
		if pc, err := x509.ParseCertificate(c.Certificate[0]); err == nil {
			c.Leaf = pc
		}
	}

	// If leaf is not there, the certificate is probably not used yet. We trust user to provide a valid certificate.
	return c.Leaf != nil && c.Leaf.NotAfter.Before(time.Now().Add(time.Minute*2))
}

const clientCertRefreshMargin = time.Minute * 5

type clientCertCache struct {
	mu    sync.Mutex
	certs map[string]*tls.Certificate
	group singleflight.Group
}

var clientCertCaches sync.Map

func getClientCertCache(c *Config) *clientCertCache {
	if v, ok := clientCertCaches.Load(c); ok {
		return v.(*clientCertCache)
	}
	v, _ := clientCertCaches.LoadOrStore(c, &clientCertCache{certs: make(map[string]*tls.Certificate)})
	return v.(*clientCertCache)
}

func acceptableCASet(acceptableCAs [][]byte) map[string]struct{} {
	if len(acceptableCAs) == 0 {
		return nil
	}
	set := make(map[string]struct{}, len(acceptableCAs))
	for _, ca := range acceptableCAs {
		set[string(ca)] = struct{}{}
	}
	return set
}

func certificateLeaf(c *tls.Certificate) *x509.Certificate {
	if c == nil || len(c.Certificate) == 0 {
		return nil
	}
	if c.Leaf == nil {
		leaf, err := x509.ParseCertificate(c.Certificate[0])
		if err != nil {
			return nil
		}
		c.Leaf = leaf
	}
	return c.Leaf
}

func chainAnchored(c *tls.Certificate, acceptable map[string]struct{}) bool {
	if len(acceptable) == 0 {
		return true
	}
	for _, der := range c.Certificate {
		parsed, err := x509.ParseCertificate(der)
		if err != nil {
			continue
		}
		if _, ok := acceptable[string(parsed.RawIssuer)]; ok {
			return true
		}
	}
	return false
}

func validateClientCert(c *tls.Certificate, acceptable map[string]struct{}, now time.Time, requireClientAuth bool) bool {
	leaf := certificateLeaf(c)
	if leaf == nil {
		return false
	}
	if now.Add(clientCertRefreshMargin).Before(leaf.NotBefore) || now.Add(clientCertRefreshMargin).After(leaf.NotAfter) {
		return false
	}
	if requireClientAuth {
		hasClientAuth := false
		for _, eku := range leaf.ExtKeyUsage {
			if eku == x509.ExtKeyUsageClientAuth {
				hasClientAuth = true
				break
			}
		}
		if !hasClientAuth {
			return false
		}
	}
	return chainAnchored(c, acceptable)
}

func selectStaticClientCert(certs []*tls.Certificate, acceptableCAs [][]byte, now time.Time) *tls.Certificate {
	acceptable := acceptableCASet(acceptableCAs)
	type candidate struct {
		cert     *tls.Certificate
		notAfter time.Time
		index    int
	}
	candidates := make([]candidate, 0, len(certs))
	for i, parsed := range certs {
		if !validateClientCert(parsed, acceptable, now, false) {
			continue
		}
		candidates = append(candidates, candidate{parsed, certificateLeaf(parsed).NotAfter, i})
	}
	if len(candidates) == 0 {
		return nil
	}
	slices.SortStableFunc(candidates, func(a, b candidate) int {
		if a.notAfter.Equal(b.notAfter) {
			return a.index - b.index
		}
		if a.notAfter.After(b.notAfter) {
			return -1
		}
		return 1
	})
	return candidates[0].cert
}

func (c *Config) selectClientAuthority(cri *tls.CertificateRequestInfo, now time.Time) (*Certificate, map[string]struct{}) {
	authorities := c.BuildClientAuthority()
	if len(authorities) == 0 {
		return nil, nil
	}
	acceptable := acceptableCASet(cri.AcceptableCAs)
	type candidate struct {
		ca       *Certificate
		notAfter time.Time
		index    int
	}
	candidates := make([]candidate, 0, len(authorities))
	for i, rawCA := range authorities {
		parsed, err := x509.ParseCertificate(rawCA.Certificate)
		if err != nil {
			continue
		}
		if now.Before(parsed.NotBefore) || now.After(parsed.NotAfter) {
			continue
		}
		if len(acceptable) > 0 {
			if _, ok := acceptable[string(parsed.RawSubject)]; !ok {
				continue
			}
		}
		candidates = append(candidates, candidate{rawCA, parsed.NotAfter, i})
	}
	if len(candidates) == 0 {
		return nil, acceptable
	}
	slices.SortStableFunc(candidates, func(a, b candidate) int {
		if a.notAfter.Equal(b.notAfter) {
			return a.index - b.index
		}
		if a.notAfter.After(b.notAfter) {
			return -1
		}
		return 1
	})
	return candidates[0].ca, acceptable
}

func (cc *clientCertCache) getOrIssue(c *Config, rawCA *Certificate, acceptable map[string]struct{}, now time.Time) *tls.Certificate {
	key := string(rawCA.Certificate)
	cc.mu.Lock()
	if kp := cc.certs[key]; kp != nil && validateClientCert(kp, acceptable, now, true) {
		cc.mu.Unlock()
		return kp
	}
	cc.mu.Unlock()

	v, err, _ := cc.group.Do(key, func() (any, error) {
		cc.mu.Lock()
		if kp := cc.certs[key]; kp != nil && validateClientCert(kp, acceptable, now, true) {
			cc.mu.Unlock()
			return kp, nil
		}
		cc.mu.Unlock()
		kp, err := issueCertificate(rawCA, c.ServerName, cert.ExtKeyUsage(x509.ExtKeyUsageClientAuth))
		if err != nil {
			return nil, err
		}
		if !validateClientCert(kp, acceptable, now, true) {
			return nil, errors.New("issued client certificate failed validation")
		}
		cc.mu.Lock()
		cc.certs[key] = kp
		cc.mu.Unlock()
		return kp, nil
	})
	if err != nil {
		errors.LogWarningInner(context.Background(), err, "failed to issue client certificate")
		return nil
	}
	return v.(*tls.Certificate)
}

func issueCertificate(rawCA *Certificate, domain string, opts ...cert.Option) (*tls.Certificate, error) {
	parent, err := cert.ParseCertificate(rawCA.Certificate, rawCA.Key)
	if err != nil {
		return nil, errors.New("failed to parse raw certificate").Base(err)
	}
	generateOpts := []cert.Option{cert.CommonName(domain), cert.DNSNames(domain)}
	generateOpts = append(generateOpts, opts...)
	newCert, err := cert.Generate(parent, generateOpts...)
	if err != nil {
		return nil, errors.New("failed to generate new certificate for ", domain).Base(err)
	}
	newCertPEM, newKeyPEM := newCert.ToPEM()
	if rawCA.BuildChain {
		newCertPEM = bytes.Join([][]byte{newCertPEM, rawCA.Certificate}, []byte("\n"))
	}
	cert, err := tls.X509KeyPair(newCertPEM, newKeyPEM)
	return &cert, err
}

func (c *Config) getCustomCA() []*Certificate {
	certs := make([]*Certificate, 0, len(c.Certificate))
	for _, certificate := range c.Certificate {
		if certificate.Usage == Certificate_AUTHORITY_ISSUE {
			certs = append(certs, certificate)
			setupOcspTicker(certificate, func(isReloaded, isOcspstapling bool) {})
		}
	}
	return certs
}

func getGetCertificateFunc(c *tls.Config, ca []*Certificate) func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
	var access sync.RWMutex

	return func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
		domain := hello.ServerName
		certExpired := false

		access.RLock()
		certificate, found := c.NameToCertificate[domain]
		access.RUnlock()

		if found {
			if !isCertificateExpired(certificate) {
				return certificate, nil
			}
			certExpired = true
		}

		if certExpired {
			newCerts := make([]tls.Certificate, 0, len(c.Certificates))

			access.Lock()
			for _, certificate := range c.Certificates {
				if !isCertificateExpired(&certificate) {
					newCerts = append(newCerts, certificate)
				} else if certificate.Leaf != nil {
					expTime := certificate.Leaf.NotAfter.Format(time.RFC3339)
					errors.LogInfo(context.Background(), "old certificate for ", domain, " (expire on ", expTime, ") discarded")
				}
			}

			c.Certificates = newCerts
			access.Unlock()
		}

		var issuedCertificate *tls.Certificate

		// Create a new certificate from existing CA if possible
		for _, rawCert := range ca {
			if rawCert.Usage == Certificate_AUTHORITY_ISSUE {
				newCert, err := issueCertificate(rawCert, domain)
				if err != nil {
					errors.LogInfoInner(context.Background(), err, "failed to issue new certificate for ", domain)
					continue
				}
				parsed, err := x509.ParseCertificate(newCert.Certificate[0])
				if err == nil {
					newCert.Leaf = parsed
					expTime := parsed.NotAfter.Format(time.RFC3339)
					errors.LogInfo(context.Background(), "new certificate for ", domain, " (expire on ", expTime, ") issued")
				} else {
					errors.LogInfoInner(context.Background(), err, "failed to parse new certificate for ", domain)
				}

				access.Lock()
				c.Certificates = append(c.Certificates, *newCert)
				issuedCertificate = &c.Certificates[len(c.Certificates)-1]
				access.Unlock()
				break
			}
		}

		if issuedCertificate == nil {
			return nil, errors.New("failed to create a new certificate for ", domain)
		}

		access.Lock()
		c.BuildNameToCertificate()
		access.Unlock()

		return issuedCertificate, nil
	}
}

func getNewGetCertificateFunc(certs []*tls.Certificate, rejectUnknownSNI bool) func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
	return func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
		if len(certs) == 0 {
			return nil, errNoCertificates
		}
		sni := strings.ToLower(hello.ServerName)
		if !rejectUnknownSNI && (len(certs) == 1 || sni == "") {
			return certs[0], nil
		}
		gsni := "*"
		if index := strings.IndexByte(sni, '.'); index != -1 {
			gsni += sni[index:]
		}
		for _, keyPair := range certs {
			if keyPair.Leaf.Subject.CommonName == sni || keyPair.Leaf.Subject.CommonName == gsni {
				return keyPair, nil
			}
			for _, name := range keyPair.Leaf.DNSNames {
				if name == sni || name == gsni {
					return keyPair, nil
				}
			}
		}
		if rejectUnknownSNI {
			return nil, errNoCertificates
		}
		return certs[0], nil
	}
}

func (c *Config) parseServerName() string {
	if IsFromMitm(c.ServerName) {
		return ""
	}
	return c.ServerName
}

func (r *RandCarrier) verifyPeerCert(rawCerts [][]byte, verifiedChains [][]*x509.Certificate) (err error) {
	// extract x509 certificates from rawCerts (verifiedChains will be nil if InsecureSkipVerify is true)
	certs := make([]*x509.Certificate, len(rawCerts))
	for i, asn1Data := range rawCerts {
		certs[i], _ = x509.ParseCertificate(asn1Data)
	}
	if len(certs) == 0 {
		return errors.New("unexpected certs")
	}

	// directly return success if pinned cert is leaf
	// or replace RootCAs if pinned cert is CA (and can be used in VerifyPeerCertByName)
	CAs := r.RootCAs
	var verifyResult verifyResult
	var verifiedCert *x509.Certificate
	if r.PinnedPeerCertSha256 != nil {
		verifyResult, verifiedCert = verifyChain(certs, r.PinnedPeerCertSha256)
		switch verifyResult {
		case certNotFound:
			return errors.New("peer cert is unrecognized (against pinnedPeerCertSha256)")
		case foundLeaf:
			return nil
		case foundCA:
			CAs = x509.NewCertPool()
			CAs.AddCert(verifiedCert)
		default:
			panic("impossible pinnedPeerCertSha256 verify result")
		}
	}

	if r.VerifyPeerCertByName != nil { // RAW's Dial() may make it empty but not nil
		opts := x509.VerifyOptions{
			Roots:         CAs,
			CurrentTime:   time.Now(),
			Intermediates: x509.NewCertPool(),
		}
		for _, cert := range certs[1:] {
			opts.Intermediates.AddCert(cert)
		}
		for _, opts.DNSName = range r.VerifyPeerCertByName {
			if _, err := certs[0].Verify(opts); err == nil {
				return nil
			}
		}
		if verifyResult == foundCA {
			errors.New("peer cert is invalid (against pinned CA and verifyPeerCertByName)")
		}
		return errors.New("peer cert is invalid (against root CAs and verifyPeerCertByName)")
	}

	if verifyResult == foundCA { // if found CA, we need to verify here
		if len(r.Config.ServerName) == 0 {
			return errors.New("Pinning CA needs a valid ServerName")
		}
		opts := x509.VerifyOptions{
			Roots:         CAs,
			CurrentTime:   time.Now(),
			Intermediates: x509.NewCertPool(),
			DNSName:       r.Config.ServerName,
		}
		for _, cert := range certs[1:] {
			opts.Intermediates.AddCert(cert)
		}
		if _, err := certs[0].Verify(opts); err == nil {
			return nil
		}
		return errors.New("peer cert is invalid (against pinned CA and serverName)")
	}

	return nil // r.PinnedPeerCertSha256==nil && r.verifyPeerCertByName==nil
}

type RandCarrier struct {
	Config               *tls.Config
	RootCAs              *x509.CertPool
	VerifyPeerCertByName []string
	PinnedPeerCertSha256 [][]byte
}

func (r *RandCarrier) Read(p []byte) (n int, err error) {
	return rand.Read(p)
}

// GetTLSConfig converts this Config into tls.Config.
func (c *Config) GetTLSConfig(opts ...Option) *tls.Config {
	root, err := c.getCertPool()
	if err != nil {
		errors.LogErrorInner(context.Background(), err, "failed to load system root certificate")
	}

	if c == nil {
		return &tls.Config{
			ClientSessionCache:     globalSessionCache,
			RootCAs:                root,
			SessionTicketsDisabled: true,
		}
	}

	randCarrier := &RandCarrier{
		RootCAs:              root,
		VerifyPeerCertByName: slices.Clone(c.VerifyPeerCertByName),
		PinnedPeerCertSha256: c.PinnedPeerCertSha256,
	}
	config := &tls.Config{
		Rand:                   randCarrier,
		ClientSessionCache:     globalSessionCache,
		RootCAs:                root,
		NextProtos:             slices.Clone(c.NextProtocol),
		SessionTicketsDisabled: !c.EnableSessionResumption,
		VerifyPeerCertificate:  randCarrier.verifyPeerCert,
	}

	randCarrier.Config = config
	if len(c.VerifyPeerCertByName) > 0 {
		config.InsecureSkipVerify = true
	} else {
		randCarrier.VerifyPeerCertByName = nil
	}
	if len(c.PinnedPeerCertSha256) > 0 {
		config.InsecureSkipVerify = true
	} else {
		randCarrier.PinnedPeerCertSha256 = nil
	}

	for _, opt := range opts {
		opt(config)
	}

	caCerts := c.getCustomCA()
	if len(caCerts) > 0 {
		config.GetCertificate = getGetCertificateFunc(config, caCerts)
	} else {
		config.GetCertificate = getNewGetCertificateFunc(c.BuildCertificates(), c.RejectUnknownSni)
	}

	staticCerts := c.BuildClientCertificates()
	if len(c.BuildClientAuthority()) > 0 || len(staticCerts) > 0 {
		cache := getClientCertCache(c)
		config.GetClientCertificate = func(cri *tls.CertificateRequestInfo) (*tls.Certificate, error) {
			now := time.Now()
			if rawCA, acceptable := c.selectClientAuthority(cri, now); rawCA != nil {
				if kp := cache.getOrIssue(c, rawCA, acceptable, now); kp != nil {
					return kp, nil
				}
			}
			if kp := selectStaticClientCert(staticCerts, cri.AcceptableCAs, now); kp != nil {
				return kp, nil
			}
			errors.LogWarning(context.Background(), "no usable client certificate: dynamic and static both unavailable")
			return nil, nil
		}
	}

	if sn := c.parseServerName(); len(sn) > 0 {
		config.ServerName = sn
	}

	if len(c.CurvePreferences) > 0 {
		config.CurvePreferences = ParseCurveName(c.CurvePreferences)
	}

	if len(config.NextProtos) == 0 {
		config.NextProtos = []string{"h2", "http/1.1"}
	}

	switch c.MinVersion {
	case "1.0":
		config.MinVersion = tls.VersionTLS10
	case "1.1":
		config.MinVersion = tls.VersionTLS11
	case "1.2":
		config.MinVersion = tls.VersionTLS12
	case "1.3":
		config.MinVersion = tls.VersionTLS13
	}

	switch c.MaxVersion {
	case "1.0":
		config.MaxVersion = tls.VersionTLS10
	case "1.1":
		config.MaxVersion = tls.VersionTLS11
	case "1.2":
		config.MaxVersion = tls.VersionTLS12
	case "1.3":
		config.MaxVersion = tls.VersionTLS13
	}

	if len(c.CipherSuites) > 0 {
		id := make(map[string]uint16)
		for _, s := range tls.CipherSuites() {
			id[s.Name] = s.ID
		}
		for _, s := range tls.InsecureCipherSuites() {
			id[s.Name] = s.ID
		}
		for n := range strings.SplitSeq(c.CipherSuites, ":") {
			n = strings.TrimSpace(n)
			if v, ok := id[n]; ok {
				config.CipherSuites = append(config.CipherSuites, v)
			}
		}
	}

	if len(c.MasterKeyLog) > 0 && c.MasterKeyLog != "none" {
		writer, err := os.OpenFile(c.MasterKeyLog, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o600)
		if err != nil {
			errors.LogErrorInner(context.Background(), err, "failed to open ", c.MasterKeyLog, " as master key log")
		} else {
			config.KeyLogWriter = writer
		}
	}
	if len(c.EchConfigList) > 0 || len(c.EchServerKeys) > 0 {
		err := ApplyECH(c, config)
		if err != nil {
			errors.LogError(context.Background(), err)
		}
	}

	return config
}

// Option for building TLS config.
type Option func(*tls.Config)

// WithDestination sets the server name in TLS config.
// Due to the incorrect structure of GetTLSConfig(), the config.ServerName will always be empty.
// So the real logic for SNI is:
// set it to dest -> overwrite it with servername(if it's len>0).
func WithDestination(dest net.Destination) Option {
	return func(config *tls.Config) {
		if config.ServerName == "" {
			config.ServerName = dest.Address.String()
		}
	}
}

func WithOverrideName(serverName string) Option {
	return func(config *tls.Config) {
		config.ServerName = serverName
	}
}

// WithNextProto sets the ALPN values in TLS config.
func WithNextProto(protocol ...string) Option {
	return func(config *tls.Config) {
		if len(config.NextProtos) == 0 {
			config.NextProtos = protocol
		}
	}
}

// ConfigFromStreamSettings fetches Config from stream settings. Nil if not found.
func ConfigFromStreamSettings(settings *internet.MemoryStreamConfig) *Config {
	if settings == nil {
		return nil
	}
	config, ok := settings.SecuritySettings.(*Config)
	if !ok {
		return nil
	}
	return config
}

var CurveMap = sync.OnceValue(func() map[string]tls.CurveID {
	CurveIDs := make(map[string]tls.CurveID)
	var mu sync.Mutex
	task.ParallelForN(math.MaxUint16+1, func(i int) error {
		curveID := tls.CurveID(i)
		if str := curveID.String(); !strings.HasPrefix(str, "CurveID(") {
			lower := strings.ToLower(str)
			mu.Lock()
			CurveIDs[lower] = curveID
			mu.Unlock()
		}
		return nil
	})
	return CurveIDs
})

func ParseCurveName(curveNames []string) []tls.CurveID {
	var curveIDs []tls.CurveID
	for _, name := range curveNames {
		if curveID, ok := CurveMap()[strings.ToLower(name)]; ok {
			curveIDs = append(curveIDs, curveID)
		} else {
			errors.LogWarning(context.Background(), "unsupported curve name: "+name)
		}
	}
	return curveIDs
}

func IsFromMitm(str string) bool {
	return strings.ToLower(str) == "frommitm"
}

type verifyResult int

const (
	certNotFound verifyResult = iota
	foundLeaf
	foundCA
)

func verifyChain(certs []*x509.Certificate, pinnedPeerCertSha256 [][]byte) (verifyResult, *x509.Certificate) {
	leafHash := GenerateCertHash(certs[0])
	for _, c := range pinnedPeerCertSha256 {
		if hmac.Equal(leafHash, c) {
			return foundLeaf, nil
		}
	}
	certs = certs[1:] // skip leaf
	for _, cert := range certs {
		certHash := GenerateCertHash(cert)
		for _, c := range pinnedPeerCertSha256 {
			if hmac.Equal(certHash, c) {
				if cert.IsCA {
					return foundCA, cert
				}
			}
		}
	}
	return certNotFound, nil
}

var bundleCertPool = sync.OnceValue(func() *x509.CertPool {
	pool := x509.NewCertPool()
	for r := range bundle.Roots() {
		cert, err := x509.ParseCertificate(r.Certificate)
		if err != nil {
			continue
		}
		if r.Constraint != nil {
			pool.AddCertWithConstraint(cert, r.Constraint)
		} else {
			pool.AddCert(cert)
		}
	}
	return pool
})

var systemCertPool = sync.OnceValue(func() *x509.CertPool {
	pool, err := x509.SystemCertPool()
	if err != nil {
		// use bundle cert pool as fallback
		pool = bundleCertPool()
	}
	return pool
})

// pool should not be modified directly, use CertPool.Clone() if needed.
func loadCA(useSystem bool) *x509.CertPool {
	var pool *x509.CertPool
	if useSystem {
		pool = systemCertPool()
	} else {
		pool = bundleCertPool()
	}
	return pool
}
