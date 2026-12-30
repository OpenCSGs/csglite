// Copyright (c) OpenCSG. Licensed under the CSGLite Enterprise Edition License.
// See ee/LICENSE for details.

package cluster

import (
	"bufio"
	"compress/gzip"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"
)

// imageProgressCallback reports streaming byte/text progress for image preparation.
type imageProgressCallback func(detail string, completedBytes, totalBytes, speedBytesPerSec int64)

// prepareDistributedImage ensures spec.Image.Ref exists locally and matches
// this node's CPU architecture across all 5 image source types.
func (m *Manager) prepareDistributedImage(
	ctx context.Context,
	exec ContainerExecutor,
	a DistributedAssignment,
	auth *DistributedRegistryAuth,
	ephemeralToken string,
	onProgress imageProgressCallback,
) error {
	img := a.Spec.Image
	policy := strings.ToLower(strings.TrimSpace(img.PullPolicy))
	if policy == "" {
		if img.SourceType == "local" {
			policy = "never"
		} else {
			policy = "if_not_present"
		}
	}

	// Check local cache first when policy allows reuse.
	if policy == "never" || policy == "if_not_present" || img.SourceType == "local" {
		if info, err := exec.ImageInspect(ctx, img.Ref); err == nil {
			return verifyImageArch(info, img.Ref)
		}
		if policy == "never" || img.SourceType == "local" {
			return fmt.Errorf("image %q is not present locally and pull_policy is %q", img.Ref, policy)
		}
	}

	switch img.SourceType {
	case "registry", "":
		if onProgress != nil {
			onProgress("pulling image from registry", 0, 0, 0)
		}
		if err := exec.ImagePull(ctx, img.Ref, auth, func(line string) {
			if onProgress != nil {
				onProgress(line, 0, 0, 0)
			}
		}); err != nil {
			return err
		}

	case "http_archive":
		if err := m.loadImageFromHTTPArchive(ctx, exec, img.Ref, img.ArchiveURL, auth, onProgress); err != nil {
			return err
		}

	case "peer":
		if err := m.loadImageFromPeer(ctx, exec, a, ephemeralToken, onProgress); err != nil {
			return err
		}

	default:
		return fmt.Errorf("unsupported image source_type %q", img.SourceType)
	}

	info, err := exec.ImageInspect(ctx, img.Ref)
	if err != nil {
		return fmt.Errorf("verify loaded image %q: %w", img.Ref, err)
	}
	return verifyImageArch(info, img.Ref)
}

func verifyImageArch(info ContainerImageInfo, ref string) error {
	got := normalizeDockerArch(info.Architecture)
	want := normalizeDockerArch(runtime.GOARCH)
	if got != "" && want != "" && got != want {
		return fmt.Errorf("image %q architecture %q does not match node architecture %q", ref, got, want)
	}
	return nil
}

// loadImageFromHTTPArchive streams an HTTP(S) .tar / .tar.gz / .tar.zst archive
// directly into `docker load` without writing large files to /tmp.
func (m *Manager) loadImageFromHTTPArchive(
	ctx context.Context,
	exec ContainerExecutor,
	ref string,
	archiveURL string,
	auth *DistributedRegistryAuth,
	onProgress imageProgressCallback,
) error {
	if err := ValidateHTTPURL(archiveURL); err != nil {
		return err
	}
	m.logf("cluster: streaming docker image %s from http_archive=%s", ref, sanitizeURLForLog(archiveURL))
	client := safeHTTPClient(120 * time.Second)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, archiveURL, nil)
	if err != nil {
		return err
	}
	applyHTTPAuth(req, auth, "")
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("fetch image archive: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("fetch image archive: HTTP %d", resp.StatusCode)
	}

	total := resp.ContentLength
	pr := newIdleProgressReader(resp.Body, 120*time.Second, func(done, speed int64) {
		if onProgress != nil {
			onProgress("downloading image archive", done, total, speed)
		}
	})
	defer func() { _ = pr.Close() }()

	stream, cleanup, err := wrapArchiveDecompressor(ctx, pr, archiveURL, m.distributedTempDir())
	if err != nil {
		return err
	}
	defer cleanup()

	refs, ids, err := exec.ImageLoad(ctx, stream)
	if err != nil {
		return err
	}
	return reconcileLoadedImageTag(ctx, exec, ref, refs, ids)
}

// loadImageFromPeer fetches a gzip-compressed `docker save` stream from a
// cluster peer (preferring high-speed LAN IP in LAN mode, or the controller-
// coordinated ephemeral pinned-TLS endpoint in public mode).
func (m *Manager) loadImageFromPeer(
	ctx context.Context,
	exec ContainerExecutor,
	a DistributedAssignment,
	ephemeralToken string,
	onProgress imageProgressCallback,
) error {
	ref := a.Spec.Image.Ref
	if a.Plan.EphemeralPeerURL != "" && a.Plan.EphemeralPeerFingerprint != "" {
		return m.loadImageFromEphemeralPeer(ctx, exec, ref, a.Plan.EphemeralPeerURL, a.Plan.EphemeralPeerFingerprint, ephemeralToken, onProgress)
	}
	if m.mode() != "" {
		return errors.New("peer image transfer in public mode requires direct LAN reachability between workers; use registry or http_archive when workers cannot reach each other directly")
	}

	candidates := m.imagePeerCandidates(a)
	if len(candidates) == 0 {
		return errors.New("no online peer node available for image transfer")
	}

	var lastErr error
	for _, peerUUID := range candidates {
		mem, ok := m.store.Member(peerUUID)
		if !ok {
			continue
		}
		endpoints := m.highSpeedPeerEndpoints(mem)
		for _, addr := range endpoints {
			m.logf("cluster: pulling docker image %s from LAN peer=%s addr=%s", ref, mem.Name, addr)
			if err := m.pullImageFromLANPeer(ctx, exec, mem, addr, ref, onProgress); err != nil {
				m.logf("cluster: docker image peer pull failed peer=%s addr=%s ref=%s: %v", mem.Name, addr, ref, err)
				lastErr = err
				if ctx.Err() != nil {
					return ctx.Err()
				}
				continue
			}
			m.logf("cluster: loaded docker image %s from LAN peer=%s addr=%s", ref, mem.Name, addr)
			return nil
		}
	}
	if lastErr != nil {
		return fmt.Errorf("peer image transfer failed: %w", lastErr)
	}
	return errors.New("peer image transfer failed: no reachable source peer")
}

func (m *Manager) imagePeerCandidates(a DistributedAssignment) []string {
	var out []string
	seen := map[string]bool{m.identity.UUID: true}
	add := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			return
		}
		seen[id] = true
		out = append(out, id)
	}
	add(a.Spec.Image.SourceNodeUUID)
	for _, id := range a.Plan.ImagePeerNodeUUIDs {
		add(id)
	}
	return out
}

func (m *Manager) pullImageFromLANPeer(
	ctx context.Context,
	exec ContainerExecutor,
	mem Member,
	addr string,
	ref string,
	onProgress imageProgressCallback,
) error {
	client := m.peers.get(mem.UUID, mem.CertFingerprint)
	reqURL := "https://" + addr + peerPathDockerImage + "?ref=" + url.QueryEscape(ref)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("peer %s answered %d: %s", mem.Name, resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	pr := newIdleProgressReader(resp.Body, 120*time.Second, func(done, speed int64) {
		if onProgress != nil {
			onProgress("streaming image from "+mem.Name, done, 0, speed)
		}
	})
	defer func() { _ = pr.Close() }()

	gz, err := gzip.NewReader(pr)
	if err != nil {
		return fmt.Errorf("decompress peer image stream: %w", err)
	}
	defer func() { _ = gz.Close() }()

	refs, ids, err := exec.ImageLoad(ctx, gz)
	if err != nil {
		return err
	}
	return reconcileLoadedImageTag(ctx, exec, ref, refs, ids)
}

func (m *Manager) loadImageFromEphemeralPeer(
	ctx context.Context,
	exec ContainerExecutor,
	ref, peerURL, wantFP, token string,
	onProgress imageProgressCallback,
) error {
	client := ephemeralPinnedHTTPClient(wantFP)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, peerURL+"?ref="+url.QueryEscape(ref), nil)
	if err != nil {
		return err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("dial ephemeral peer image server: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("ephemeral peer answered %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	pr := newIdleProgressReader(resp.Body, 120*time.Second, func(done, speed int64) {
		if onProgress != nil {
			onProgress("streaming image from cluster peer", done, 0, speed)
		}
	})
	defer func() { _ = pr.Close() }()
	gz, err := gzip.NewReader(pr)
	if err != nil {
		return err
	}
	defer func() { _ = gz.Close() }()
	refs, ids, err := exec.ImageLoad(ctx, gz)
	if err != nil {
		return err
	}
	return reconcileLoadedImageTag(ctx, exec, ref, refs, ids)
}

func reconcileLoadedImageTag(ctx context.Context, exec ContainerExecutor, wantRef string, loadedRefs, loadedIDs []string) error {
	if _, err := exec.ImageInspect(ctx, wantRef); err == nil {
		return nil
	}
	// If the archive contained a single image under a different tag or image ID,
	// tag it to wantRef so subsequent inspect/run succeeds cleanly.
	if len(loadedRefs) == 1 && loadedRefs[0] != wantRef {
		return exec.ImageTag(ctx, loadedRefs[0], wantRef)
	}
	if len(loadedRefs) == 0 && len(loadedIDs) == 1 {
		return exec.ImageTag(ctx, loadedIDs[0], wantRef)
	}
	return fmt.Errorf("archive loaded images %v (IDs %v) which did not match requested image %q", loadedRefs, loadedIDs, wantRef)
}

// handlePeerDockerImage serves GET /cluster/v1/docker-image?ref=<ref> over mTLS,
// streaming `docker save <ref> | gzip` with a bounded concurrency semaphore so
// multi-node fan-out cannot exhaust host memory/CPU.
func (a *peerAPI) handlePeerDockerImage(w http.ResponseWriter, r *http.Request) {
	if !a.m.distributedClusterEnabled() {
		writeCodedError(w, http.StatusForbidden, "distributed cluster feature is not enabled", "feature_not_licensed")
		return
	}
	ref := strings.TrimSpace(r.URL.Query().Get("ref"))
	if ref == "" || dockerRefUnsafe.MatchString(ref) || strings.HasPrefix(ref, "-") {
		writeCodedError(w, http.StatusBadRequest, "invalid image ref", "bad_request")
		return
	}
	exec := a.m.dockerExecutor()
	if _, err := exec.ImageInspect(r.Context(), ref); err != nil {
		writeCodedError(w, http.StatusNotFound, "image not present on this node", "not_found")
		return
	}
	a.m.streamDockerImageGzip(r.Context(), w, exec, ref)
}

func (m *Manager) streamDockerImageGzip(ctx context.Context, w http.ResponseWriter, exec ContainerExecutor, ref string) {
	sem := m.peerImageSaveSem
	if sem != nil {
		select {
		case sem <- struct{}{}:
			defer func() { <-sem }()
		case <-ctx.Done():
			writeCodedError(w, http.StatusRequestTimeout, "request cancelled", "cancelled")
			return
		}
	}
	w.Header().Set("Content-Type", "application/gzip")
	w.WriteHeader(http.StatusOK)
	gz, err := gzip.NewWriterLevel(w, gzip.BestSpeed)
	if err != nil {
		return
	}
	_ = exec.ImageSave(ctx, ref, gz)
	_ = gz.Close()
}

// ephemeralTransferServer hosts a single-use, fingerprint-pinned TLS + bearer
// token listener on a node's high-speed LAN IP for public-mode peer transfers.
type ephemeralTransferServer struct {
	URL         string
	Fingerprint string
	Token       string
	closeOnce   sync.Once
	srv         *http.Server
	ln          net.Listener
}

func (s *ephemeralTransferServer) Close() {
	if s == nil {
		return
	}
	s.closeOnce.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = s.srv.Shutdown(ctx)
		_ = s.ln.Close()
	})
}

func startEphemeralTransferServer(bindIP string, handler http.Handler, ttl time.Duration) (*ephemeralTransferServer, error) {
	if net.ParseIP(bindIP) == nil {
		return nil, errors.New("valid interconnect IP required for ephemeral peer transfer")
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 62))
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: "csglite-ephemeral-transfer"},
		NotBefore:    time.Now().Add(-time.Minute),
		NotAfter:     time.Now().Add(ttl + 5*time.Minute),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP(bindIP)},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	fp := CertFingerprint(leaf)
	var tokBytes [32]byte
	if _, err := rand.Read(tokBytes[:]); err != nil {
		return nil, err
	}
	token := hex.EncodeToString(tokBytes[:])

	rawLn, err := net.Listen("tcp", net.JoinHostPort(bindIP, "0"))
	if err != nil {
		return nil, err
	}
	tlsCfg := &tls.Config{
		MinVersion: tls.VersionTLS12,
		Certificates: []tls.Certificate{{
			Certificate: [][]byte{der},
			PrivateKey:  key,
			Leaf:        leaf,
		}},
	}
	tlsLn := tls.NewListener(rawLn, tlsCfg)
	authHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !hmacEqual(got, token) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		handler.ServeHTTP(w, r)
	})
	srv := &http.Server{Handler: authHandler, ReadHeaderTimeout: 10 * time.Second}
	ep := &ephemeralTransferServer{
		URL:         "https://" + rawLn.Addr().String(),
		Fingerprint: fp,
		Token:       token,
		srv:         srv,
		ln:          tlsLn,
	}
	go func() { _ = srv.Serve(tlsLn) }()
	time.AfterFunc(ttl, ep.Close)
	return ep, nil
}

func ephemeralPinnedHTTPClient(wantFP string) *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			Proxy: nil,
			TLSClientConfig: &tls.Config{
				MinVersion:         tls.VersionTLS12,
				InsecureSkipVerify: true, //nolint:gosec // pinned by exact certificate SHA-256 fingerprint below
				VerifyPeerCertificate: func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
					if len(rawCerts) == 0 {
						return errors.New("ephemeral peer presented no certificate")
					}
					leaf, err := x509.ParseCertificate(rawCerts[0])
					if err != nil {
						return err
					}
					if CertFingerprint(leaf) != wantFP {
						return errors.New("ephemeral peer certificate fingerprint mismatch")
					}
					return nil
				},
			},
			DialContext:         (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			TLSHandshakeTimeout: 5 * time.Second,
		},
	}
}

// safeHTTPClient returns an HTTP client that rejects non-HTTP(S) redirect schemes
// and applies bounded dial/header timeouts while leaving body streaming open for
// multi-GB transfers (guarded by idleProgressReader).
func safeHTTPClient(headerTimeout time.Duration) *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: headerTimeout,
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("too many HTTP redirects")
			}
			return ValidateHTTPURL(req.URL.String())
		},
	}
}

func applyHTTPAuth(req *http.Request, auth *DistributedRegistryAuth, bearerToken string) {
	if strings.TrimSpace(bearerToken) != "" {
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(bearerToken))
		return
	}
	if auth == nil || auth.IsEmpty() {
		return
	}
	if strings.TrimSpace(auth.Token) != "" {
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(auth.Token))
	} else if auth.Username != "" {
		req.SetBasicAuth(auth.Username, auth.Password)
	}
}

// wrapArchiveDecompressor detects gzip/zstd/plain tar from magic bytes or URL
// suffix so callers can stream .tar, .tar.gz, .tgz, or .tar.zst without buffering.
func wrapArchiveDecompressor(ctx context.Context, r io.Reader, nameHint, tempDir string) (io.Reader, func(), error) {
	br := bufio.NewReaderSize(r, 64<<10)
	magic, err := br.Peek(4)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, func() {}, err
	}
	lower := strings.ToLower(nameHint)
	// Gzip magic: 1f 8b
	if (len(magic) >= 2 && magic[0] == 0x1f && magic[1] == 0x8b) || strings.HasSuffix(lower, ".gz") || strings.HasSuffix(lower, ".tgz") {
		gz, err := gzip.NewReader(br)
		if err != nil {
			return nil, func() {}, fmt.Errorf("open gzip stream: %w", err)
		}
		return gz, func() { _ = gz.Close() }, nil
	}
	// Zstd magic: 28 b5 2f fd
	if (len(magic) >= 4 && magic[0] == 0x28 && magic[1] == 0xb5 && magic[2] == 0x2f && magic[3] == 0xfd) || strings.HasSuffix(lower, ".zst") || strings.HasSuffix(lower, ".zstd") {
		zstdBin, lookErr := exec.LookPath("zstd")
		if lookErr != nil {
			return nil, func() {}, errors.New("zstd archive requires the `zstd` binary on the node (install zstd or use .tar / .tar.gz)")
		}
		zctx, zcancel := context.WithCancel(ctx)
		cmd := exec.CommandContext(zctx, zstdBin, "-d", "-c")
		if tempDir != "" {
			cmd.Env = withTempDirEnv(os.Environ(), tempDir)
		}
		cmd.Stdin = br
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			zcancel()
			return nil, func() {}, err
		}
		if err := cmd.Start(); err != nil {
			zcancel()
			return nil, func() {}, err
		}
		return stdout, func() {
			zcancel()
			_ = stdout.Close()
			_ = cmd.Wait()
		}, nil
	}
	return br, func() {}, nil
}

// idleProgressReader wraps an io.ReadCloser, reports byte progress & speed, and
// closes the underlying stream if no bytes advance for idleTimeout (supporting
// >100 GB files without arbitrary fixed total-duration timeouts).
type idleProgressReader struct {
	rc          io.ReadCloser
	idleTimeout time.Duration
	onProgress  func(done, speed int64)

	mu         sync.Mutex
	done       int64
	lastBytes  int64
	lastTick   time.Time
	lastReport time.Time
	closed     bool
	stopCh     chan struct{}
	timedOut   bool
}

func newIdleProgressReader(rc io.ReadCloser, idleTimeout time.Duration, onProgress func(done, speed int64)) *idleProgressReader {
	now := time.Now()
	p := &idleProgressReader{
		rc:          rc,
		idleTimeout: idleTimeout,
		onProgress:  onProgress,
		lastTick:    now,
		lastReport:  now,
		stopCh:      make(chan struct{}),
	}
	if idleTimeout > 0 {
		go p.watchIdle()
	}
	return p
}

func (p *idleProgressReader) watchIdle() {
	checkEvery := p.idleTimeout / 4
	if checkEvery < time.Second {
		checkEvery = time.Second
	}
	if checkEvery > 10*time.Second {
		checkEvery = 10 * time.Second
	}
	t := time.NewTicker(checkEvery)
	defer t.Stop()
	for {
		select {
		case <-p.stopCh:
			return
		case <-t.C:
			p.mu.Lock()
			stalled := !p.closed && time.Since(p.lastTick) > p.idleTimeout
			if stalled {
				p.timedOut = true
			}
			p.mu.Unlock()
			if stalled {
				_ = p.rc.Close()
				return
			}
		}
	}
}

func (p *idleProgressReader) Read(buf []byte) (int, error) {
	n, err := p.rc.Read(buf)
	if n > 0 {
		now := time.Now()
		p.mu.Lock()
		p.done += int64(n)
		p.lastTick = now
		shouldReport := p.onProgress != nil && now.Sub(p.lastReport) >= 500*time.Millisecond
		var done, speed int64
		if shouldReport {
			elapsed := now.Sub(p.lastReport).Seconds()
			if elapsed > 0 {
				speed = int64(float64(p.done-p.lastBytes) / elapsed)
			}
			done = p.done
			p.lastBytes = p.done
			p.lastReport = now
		}
		p.mu.Unlock()
		if shouldReport {
			p.onProgress(done, speed)
		}
	}
	if err != nil {
		p.mu.Lock()
		timedOut := p.timedOut
		p.mu.Unlock()
		if timedOut {
			return n, fmt.Errorf("transfer stalled for %s without progress", p.idleTimeout)
		}
	}
	return n, err
}

func (p *idleProgressReader) Close() error {
	p.mu.Lock()
	already := p.closed
	p.closed = true
	p.mu.Unlock()
	if !already {
		close(p.stopCh)
	}
	return p.rc.Close()
}

// highSpeedPeerEndpoints returns candidate host:port endpoints for mem,
// preferring high-speed interconnect IPs that share a common subnet with this
// node, falling back to m.dir.Candidates(mem.UUID).
func (m *Manager) highSpeedPeerEndpoints(mem Member) []string {
	var out []string
	seen := map[string]bool{}
	add := func(addr string) {
		addr = strings.TrimSpace(addr)
		if addr == "" || seen[addr] {
			return
		}
		seen[addr] = true
		out = append(out, addr)
	}

	port := mem.ClusterPort
	if port <= 0 {
		port = portOf(DefaultListenAddr)
	}
	localSt := m.cachedLocalStatus(context.Background())
	peerSt := m.candidateStatus(mem.UUID)
	if localSt != nil && localSt.Capabilities != nil && peerSt != nil && peerSt.Capabilities != nil {
		localNets := activeIPv4Subnets(localSt.Capabilities.Network.Interfaces)
		type scoredIP struct {
			ip    string
			speed int
		}
		var matches []scoredIP
		for _, iface := range peerSt.Capabilities.Network.Interfaces {
			if !strings.EqualFold(iface.State, "up") {
				continue
			}
			for _, hs := range interfaceHostSubnets(iface) {
				if localNets[hs.subnet] {
					matches = append(matches, scoredIP{ip: hs.ip, speed: iface.SpeedMbps})
				}
			}
		}
		// Prefer highest link speed shared subnet first (e.g., 200GbE over 1GbE).
		for i := 1; i < len(matches); i++ {
			for j := i; j > 0 && matches[j].speed > matches[j-1].speed; j-- {
				matches[j], matches[j-1] = matches[j-1], matches[j]
			}
		}
		for _, m := range matches {
			add(endpoint(m.ip, port))
		}
	}
	for _, c := range m.dir.Candidates(mem.UUID) {
		add(c)
	}
	return out
}

type hostSubnet struct {
	ip     string
	subnet string
}

// interfaceHostSubnets pairs each real host IPv4 address from #6
// NetInterfaceInfo.IPv4Addrs with its containing subnet CIDR from
// NetInterfaceInfo.IPv4CIDRs (because #6 collectInterfaceIPs formats
// IPv4CIDRs via net.IPNet.String(), which masks to the network address such as
// "192.168.100.0/24"). Also supports host-CIDRs ("192.168.100.11/24") when
// IPv4Addrs is omitted.
func interfaceHostSubnets(iface NetInterfaceInfo) []hostSubnet {
	var nets []*net.IPNet
	var fallback []hostSubnet
	for _, cidr := range iface.IPv4CIDRs {
		ip, ipNet, err := net.ParseCIDR(cidr)
		if err != nil || ip == nil || ipNet == nil {
			continue
		}
		ip4 := ip.To4()
		if ip4 == nil || ip4.IsLoopback() {
			continue
		}
		nets = append(nets, ipNet)
		// If cidr carries a non-network host IP (e.g. "10.100.1.11/24"), record as fallback.
		ones, bits := ipNet.Mask.Size()
		if !ip4.Equal(ipNet.IP.To4()) || (bits == 32 && ones >= 31) {
			fallback = append(fallback, hostSubnet{ip: ip4.String(), subnet: ipNet.String()})
		}
	}

	var out []hostSubnet
	seen := map[string]bool{}
	for _, rawIP := range iface.IPv4Addrs {
		ip := net.ParseIP(strings.TrimSpace(rawIP))
		if ip == nil {
			continue
		}
		ip4 := ip.To4()
		if ip4 == nil || ip4.IsLoopback() {
			continue
		}
		for _, ipNet := range nets {
			if ipNet.Contains(ip4) {
				key := ip4.String() + "|" + ipNet.String()
				if !seen[key] {
					seen[key] = true
					out = append(out, hostSubnet{ip: ip4.String(), subnet: ipNet.String()})
				}
			}
		}
	}
	if len(out) > 0 {
		return out
	}
	return fallback
}

func activeIPv4Subnets(ifaces []NetInterfaceInfo) map[string]bool {
	out := map[string]bool{}
	for _, iface := range ifaces {
		if !strings.EqualFold(iface.State, "up") {
			continue
		}
		for _, cidr := range iface.IPv4CIDRs {
			_, ipNet, err := net.ParseCIDR(cidr)
			if err != nil || ipNet == nil {
				continue
			}
			if ip4 := ipNet.IP.To4(); ip4 == nil || ip4.IsLoopback() {
				continue
			}
			out[ipNet.String()] = true
		}
	}
	return out
}

// shortHash returns a deterministic short SHA-256 hex digest.
func shortHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])[:16]
}

// sanitizeURLForLog strips userinfo and query strings so signed URLs or
// credentials embedded in URLs are never written to logs.
func sanitizeURLForLog(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "<invalid-url>"
	}
	u.User = nil
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}
