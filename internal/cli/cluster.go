package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/opencsgs/csglite/ee/cluster"
	"github.com/opencsgs/csglite/internal/config"
	"github.com/spf13/cobra"
)

// newClusterCmd manages LAN and public compute clusters through the local
// server. Public join also provisions and starts the local worker service.
func newClusterCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "cluster",
		Short: "Discover, pair and manage CSGLite cluster nodes",
		Long: strings.Join([]string{
			"Manage the LAN or public compute cluster this node belongs to.",
			"",
			"Nodes on the same network discover each other automatically. One node",
			"creates the cluster and hands out a join token; every other machine joins",
			"with that token (or is invited with the admission code it shows). Members",
			"recognise each other by certificate, so an IP change after a reboot needs",
			"no action. Requests for a model this node lacks are routed to a member",
			"that holds it.",
			"Public workers instead connect outbound to an HTTPS Master: 'cluster join",
			"TOKEN --gateway URL' configures and starts the worker in one command.",
			"",
			"A plain single machine keeps all of this off: no listener, no multicast,",
			"no polling. Networking starts when the machine is given a cluster secret",
			"or token, or when one of these commands pairs it.",
			"",
			"The Community edition may pair two nodes; an Enterprise license lifts the cap.",
			"",
			"Examples:",
			"  csghub-lite cluster create --name lab",
			"  csghub-lite cluster join csgl1-<cluster-uuid>-<secret>",
			"  csghub-lite cluster join TOKEN --server https://master.example.com:8080",
			"  csghub-lite cluster status",
			"  csghub-lite cluster code            # show this node's admission code",
			"  csghub-lite cluster invite <uuid> <code>",
			"  csghub-lite cluster models",
			"  csghub-lite cluster sync Qwen3-8B-GGUF --all",
			"  csghub-lite cluster drain           # stop taking new work on this node",
			"  csghub-lite cluster leave",
		}, "\n"),
	}
	cmd.AddCommand(
		newClusterLoginTokenCmd(),
		newClusterPublicConfigureCmd(),
		newClusterShareCmd(false),
		newClusterShareCmd(true),
		newClusterStatusCmd(),
		newClusterCreateCmd(),
		newClusterJoinCmd(),
		newClusterLeaveCmd(),
		newClusterTokenCmd(),
		newClusterCodeCmd(),
		newClusterNodesCmd(),
		newClusterCapabilitiesCmd(),
		newClusterDiscoveredCmd(),
		newClusterInviteCmd(),
		newClusterRemoveCmd(),
		newClusterModelsCmd(),
		newClusterDeploymentsCmd(),
		newClusterDistributedCmd(),
		newClusterSyncCmd(),
		newClusterExplainCmd(),
		newClusterToggleCmd("enable", "/api/cluster/enable", "Switch cluster networking on (listener and discovery) without joining yet"),
		newClusterToggleCmd("disable", "/api/cluster/disable", "Switch cluster networking off; the node goes dormant (leave first if it is a member)"),
		newClusterStateCmd("drain", cluster.NodeStateDrain, "Finish in-flight requests on this node and take no new ones"),
		newClusterStateCmd("activate", cluster.NodeStateActive, "Return this node to active duty"),
		newClusterStateCmd("maintenance", cluster.NodeStateMaintenance, "Take this node out of routing and model sync"),
	)
	return cmd
}

type clusterClient struct {
	baseURL string
}

func newClusterClient() (*clusterClient, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, fmt.Errorf("loading config: %w", err)
	}
	base := serverBaseURL(cfg)
	if !serverHealthy(base) {
		return nil, fmt.Errorf("csghub-lite is not running at %s; start it with 'csghub-lite serve' first", base)
	}
	return &clusterClient{baseURL: base}, nil
}

// clusterAPIError carries the cluster error envelope, including the license
// cap fields, so the CLI can print an actionable message.
type clusterAPIError struct {
	Status          int
	Message         string
	Code            string
	Feature         string
	EditionRequired string
	Limit           int
	Current         int
}

func (e *clusterAPIError) Error() string {
	if e.Code == "feature_not_licensed" {
		if e.Limit > 0 {
			return fmt.Sprintf("%s\nThe Community edition supports up to %d nodes (currently %d). Import a CSGLite Enterprise license with 'csghub-lite license install' to add more.", e.Message, e.Limit, e.Current)
		}
		return fmt.Sprintf("%s\nImport a CSGLite Enterprise license with 'csghub-lite license install' to enable this feature.", e.Message)
	}
	if e.Code == "cluster_disabled" {
		return e.Message
	}
	return e.Message
}

func (c *clusterClient) do(method, path string, body any, out any) error {
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(encoded)
	}
	req, err := http.NewRequest(method, c.baseURL+path, reader)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client := &http.Client{Timeout: 45 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("contacting server at %s: %w", c.baseURL, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		apiErr := &clusterAPIError{Status: resp.StatusCode}
		var envelope struct {
			Error           json.RawMessage `json:"error"`
			Code            string          `json:"code"`
			Feature         string          `json:"feature"`
			EditionRequired string          `json:"edition_required"`
			Limit           int             `json:"limit"`
			Current         int             `json:"current"`
		}
		if json.Unmarshal(data, &envelope) == nil {
			apiErr.Code = envelope.Code
			apiErr.Feature = envelope.Feature
			apiErr.EditionRequired = envelope.EditionRequired
			apiErr.Limit = envelope.Limit
			apiErr.Current = envelope.Current
			var msg string
			if json.Unmarshal(envelope.Error, &msg) != nil {
				var nested struct {
					Message string `json:"message"`
				}
				if json.Unmarshal(envelope.Error, &nested) == nil {
					msg = nested.Message
				}
			}
			apiErr.Message = msg
		}
		if apiErr.Message == "" {
			apiErr.Message = fmt.Sprintf("server returned %s", resp.Status)
		}
		return apiErr
	}
	if out != nil && len(data) > 0 {
		return json.Unmarshal(data, out)
	}
	return nil
}

func (c *clusterClient) view() (cluster.ClusterView, error) {
	var v cluster.ClusterView
	err := c.do(http.MethodGet, "/api/cluster", nil, &v)
	return v, err
}

func newClusterStatusCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show this node, the cluster and every member",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClusterClient()
			if err != nil {
				return err
			}
			v, err := c.view()
			if err != nil {
				return err
			}
			if asJSON {
				return printJSON(v)
			}
			printClusterView(v)
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the raw JSON view")
	return cmd
}

func printClusterView(v cluster.ClusterView) {
	fprintClusterView(os.Stdout, v)
}

func fprintClusterView(out io.Writer, v cluster.ClusterView) {
	_, _ = fmt.Fprintf(out, "Node:     %s (%s)\n", v.Node.Name, v.Node.UUID)
	_, _ = fmt.Fprintf(out, "Version:  %s   cluster port %d   api port %d\n", v.Node.Version, v.Node.ClusterPort, v.Node.APIPort)
	if v.Cluster == nil {
		if !v.Active {
			_, _ = fmt.Fprintln(out, "Cluster:  none; cluster networking is off (dormant). 'cluster create', 'cluster join <token>' or 'cluster enable' switches it on.")
			return
		}
		_, _ = fmt.Fprintln(out, "Cluster:  none (create one with 'cluster create' or join with 'cluster join <token>')")
		if v.DiscoveredCount > 0 {
			_, _ = fmt.Fprintf(out, "Seen on the network: %d unpaired node(s); run 'cluster discovered'\n", v.DiscoveredCount)
		}
		return
	}
	limit := "unlimited"
	if v.NodeLimit > 0 {
		limit = fmt.Sprintf("%d", v.NodeLimit)
	}
	edition := "Community"
	if v.Licensed {
		edition = "Enterprise"
	}
	_, _ = fmt.Fprintf(out, "Cluster:  %s (%s)\n", v.Cluster.Name, v.Cluster.UUID)
	_, _ = fmt.Fprintf(out, "Nodes:    %d / %s (%s edition)\n", len(v.Members), limit, edition)
	_, _ = fmt.Fprintf(out, "Routing:  %s, prefer local %v, state %s\n", v.Settings.RoutingMode, v.Settings.PreferLocal, v.Settings.State)
	if v.DistributedClusterEnabled {
		probed, gpuReady, rdmaReady := 0, 0, 0
		for _, m := range v.Members {
			if !m.Online || m.Status == nil || m.Status.Capabilities == nil {
				continue
			}
			probed++
			if m.Status.Capabilities.Docker.GPUReady() {
				gpuReady++
			}
			if m.Status.Capabilities.Network.RDMAReady() {
				rdmaReady++
			}
		}
		if probed > 0 {
			_, _ = fmt.Fprintf(out, "Dist:     %d/%d Docker+GPU ready, %d RDMA ready (run 'cluster capabilities')\n", gpuReady, probed, rdmaReady)
		}
	}
	if v.ModelSourceMixed {
		_, _ = fmt.Fprintln(out, "Warning:  members use different model sources; model ids may not mean the same files")
	}
	_, _ = fmt.Fprintln(out)
	fprintClusterMembers(out, v.Members)
}

func printClusterMembers(members []cluster.NodeView) {
	fprintClusterMembers(os.Stdout, members)
}

func fprintClusterMembers(out io.Writer, members []cluster.NodeView) {
	w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "NAME\tHEALTH\tSTATE\tADDRESS\tGPU\tVRAM\tLOADED\tINFLIGHT\tVERSION\tUUID")
	for _, m := range members {
		name := m.Name
		if m.Local {
			name += " (this node)"
		}
		state, gpu, vram, loaded, inflight, version := "-", "-", "-", "-", "-", "-"
		if m.StatusScope == "connectivity_only" {
			state = "Master-managed"
		}
		if st := m.Status; st != nil {
			state = string(st.State)
			if !st.Licensed {
				state += " (node quota exceeded)"
			}
			if len(st.GPUs) > 0 {
				gpu = st.GPUs[0].Name
				if len(st.GPUs) > 1 {
					gpu = fmt.Sprintf("%s x%d", gpu, len(st.GPUs))
				}
			}
			if total := st.VRAMTotal(); total > 0 {
				vram = fmt.Sprintf("%.1f/%.1f GB", float64(total-st.VRAMFree())/(1<<30), float64(total)/(1<<30))
			}
			n := 0
			for _, ms := range st.Models {
				if ms.Loaded || ms.Loading {
					n++
				}
			}
			loaded = fmt.Sprintf("%d/%d", n, len(st.Models))
			inflight = fmt.Sprintf("%d", st.Inflight)
			version = st.Version
		}
		health := string(m.Health)
		if m.LastError != "" && !m.Online {
			health += " (" + truncateText(m.LastError, 40) + ")"
		}
		_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", name, health, state, m.Addr, gpu, vram, loaded, inflight, version, m.UUID)
	}
	_ = w.Flush()
}

func truncateText(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

func newClusterCreateCmd() *cobra.Command {
	var name string
	cmd := &cobra.Command{
		Use:   "create",
		Short: "Found a new cluster on this node and print the join token",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClusterClient()
			if err != nil {
				return err
			}
			var out struct {
				Cluster   cluster.ClusterInfo `json:"cluster"`
				JoinToken string              `json:"join_token"`
			}
			if err := c.do(http.MethodPost, "/api/cluster", map[string]string{"name": name}, &out); err != nil {
				return err
			}
			fmt.Printf("Created cluster %q (%s).\n\n", out.Cluster.Name, out.Cluster.UUID)
			fmt.Printf("Join token (shown once; rotate with 'cluster token --rotate'):\n  %s\n\n", out.JoinToken)
			fmt.Println("On each other machine run:")
			if out.Cluster.Topology == "public" {
				fmt.Printf("  csghub-lite cluster join %s --gateway https://<master-host>:8080\n", out.JoinToken)
			} else {
				fmt.Printf("  csghub-lite cluster join %s\n", out.JoinToken)
			}
			fmt.Printf("or set %s before its first start.\n", "CSGHUB_LITE_CLUSTER_JOIN_TOKEN")
			return nil
		},
	}
	cmd.Flags().StringVar(&name, "name", "", "display name for the cluster")
	return cmd
}

func newClusterJoinCmd() *cobra.Command {
	var address, gateway, server, caFile string
	var tokenStdin, allowHTTP bool
	cmd := &cobra.Command{
		Use:     "join [token]",
		Short:   "Join the cluster named by a join token",
		Long:    "Join a LAN cluster, or configure and start a public worker with --gateway or --server. Joining a public Master grants it control of model deployments on this node.",
		Example: "  csghub-lite cluster join TOKEN --gateway https://master.example.com:8080\n  csghub-lite cluster join TOKEN --server https://master.example.com:8080 --ca-file gateway-ca.pem\n  csghub-lite cluster join --gateway https://master.example.com:8080 --token-stdin",
		Args:    cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var token string
			if tokenStdin {
				if len(args) != 0 {
					return fmt.Errorf("use a token argument or --token-stdin")
				}
				raw, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), 4097))
				if err != nil {
					return err
				}
				if len(raw) > 4096 {
					return fmt.Errorf("join token is too long")
				}
				token = strings.TrimSpace(string(raw))
			} else if len(args) == 1 {
				token = strings.TrimSpace(args[0])
			}
			if token == "" {
				return fmt.Errorf("a join token is required; use --token-stdin to read it safely")
			}
			target, err := clusterJoinGateway(gateway, server, address, allowHTTP)
			if err != nil {
				return err
			}
			if target != "" {
				return joinPublicWorker(cmd, token, target, caFile, cmd.Flags().Changed("ca-file"))
			}
			if cmd.Flags().Changed("gateway") || cmd.Flags().Changed("server") || cmd.Flags().Changed("ca-file") || allowHTTP {
				return fmt.Errorf("a public Master address is required with --gateway, --server, --ca-file or --allow-http")
			}
			c, err := newClusterClient()
			if err != nil {
				return err
			}
			var v cluster.ClusterView
			if err := c.do(http.MethodPost, "/api/cluster/join", map[string]string{"token": token, "address": address}, &v); err != nil {
				return err
			}
			if v.Cluster != nil {
				fmt.Printf("Joined cluster %q (%s) with %d member(s).\n", v.Cluster.Name, v.Cluster.UUID, len(v.Members))
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&address, "address", "", "cluster endpoint (host or host:port) of a member when it cannot be discovered")
	cmd.Flags().StringVar(&gateway, "gateway", "", "public Master origin; automatically configure and start this worker")
	cmd.Flags().BoolVar(&allowHTTP, "allow-http", false, "allow an explicit public Master HTTP origin")
	cmd.Flags().StringVar(&server, "server", "", "alias for --gateway")
	cmd.Flags().StringVar(&caFile, "ca-file", "", "trusted private CA file for a public Master")
	cmd.Flags().BoolVar(&tokenStdin, "token-stdin", false, "read the join token from standard input")
	return cmd
}

func newClusterLeaveCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "leave",
		Short: "Leave the cluster and end Master control; keep node identity and local model files",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClusterClient()
			if err != nil {
				return err
			}
			if err := c.do(http.MethodDelete, "/api/cluster", nil, nil); err != nil {
				return err
			}
			cmd.Println("Left the cluster.")
			return nil
		},
	}
}

func newClusterTokenCmd() *cobra.Command {
	var rotate bool
	cmd := &cobra.Command{
		Use:   "token",
		Short: "Show the join token, or mint a new one with --rotate",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClusterClient()
			if err != nil {
				return err
			}
			var out struct {
				Token     string `json:"token"`
				Available bool   `json:"available"`
			}
			method, path := http.MethodGet, "/api/cluster/token"
			if rotate {
				method, path = http.MethodPost, "/api/cluster/token/rotate"
			}
			if err := c.do(method, path, nil, &out); err != nil {
				return err
			}
			if !out.Available {
				fmt.Println("The join token is only shown in the server process that minted it. Run 'cluster token --rotate' to mint a new one; paired members are unaffected.")
				return nil
			}
			fmt.Println(out.Token)
			return nil
		},
	}
	cmd.Flags().BoolVar(&rotate, "rotate", false, "mint a new join token and invalidate the old one")
	return cmd
}

func newClusterCodeCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "code",
		Short: "Show this unpaired node's admission code for 'cluster invite' on a member",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClusterClient()
			if err != nil {
				return err
			}
			var out struct {
				Code      string    `json:"code"`
				ExpiresAt time.Time `json:"expires_at"`
			}
			if err := c.do(http.MethodGet, "/api/cluster/code", nil, &out); err != nil {
				return err
			}
			fmt.Printf("Admission code: %s (valid until %s, single use)\n", out.Code, out.ExpiresAt.Local().Format("15:04:05"))
			fmt.Println("On a cluster member run: csghub-lite cluster invite <this node's uuid> " + out.Code)
			return nil
		},
	}
}

func newClusterNodesCmd() *cobra.Command {
	var asJSON bool
	var wide bool
	cmd := &cobra.Command{
		Use:   "nodes",
		Short: "List cluster members",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClusterClient()
			if err != nil {
				return err
			}
			v, err := c.view()
			if err != nil {
				return err
			}
			if asJSON {
				return printJSON(v.Members)
			}
			if wide {
				printClusterMembersWide(v.Members)
				return nil
			}
			printClusterMembers(v.Members)
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the raw JSON list")
	cmd.Flags().BoolVar(&wide, "wide", false, "include architecture, Docker runtime, and RDMA columns")
	return cmd
}

func printClusterMembersWide(members []cluster.NodeView) {
	fprintClusterMembersWide(os.Stdout, members)
}

func fprintClusterMembersWide(out io.Writer, members []cluster.NodeView) {
	w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "NAME\tHEALTH\tSTATE\tADDRESS\tGPU\tVRAM\tLOADED\tINFLIGHT\tVERSION\tARCH\tDOCKER\tRDMA\tUUID")
	for _, m := range members {
		name := m.Name
		if m.Local {
			name += " (this node)"
		}
		state, gpu, vram, loaded, inflight, version, arch, dockerCol, rdmaCol := "-", "-", "-", "-", "-", "-", "-", "-", "-"
		if m.StatusScope == "connectivity_only" {
			state = "Master-managed"
		}
		if st := m.Status; st != nil {
			state = string(st.State)
			if !st.Licensed {
				state += " (node quota exceeded)"
			}
			if len(st.GPUs) > 0 {
				gpu = st.GPUs[0].Name
				if len(st.GPUs) > 1 {
					gpu = fmt.Sprintf("%s x%d", gpu, len(st.GPUs))
				}
			}
			if total := st.VRAMTotal(); total > 0 {
				vram = fmt.Sprintf("%.1f/%.1f GB", float64(total-st.VRAMFree())/(1<<30), float64(total)/(1<<30))
			}
			n := 0
			for _, ms := range st.Models {
				if ms.Loaded || ms.Loading {
					n++
				}
			}
			loaded = fmt.Sprintf("%d/%d", n, len(st.Models))
			inflight = fmt.Sprintf("%d", st.Inflight)
			version = st.Version
			if st.OS != "" && st.Arch != "" {
				arch = st.OS + "/" + st.Arch
			} else if st.Arch != "" {
				arch = st.Arch
			}
			if st.Capabilities != nil {
				dockerCol = formatDockerSummary(st.Capabilities.Docker)
				rdmaCol = formatInterconnectSummary(st.Capabilities.Network)
			}
		}
		health := string(m.Health)
		if m.LastError != "" && !m.Online {
			health += " (" + truncateText(m.LastError, 40) + ")"
		}
		_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", name, health, state, m.Addr, gpu, vram, loaded, inflight, version, arch, dockerCol, rdmaCol, m.UUID)
	}
	_ = w.Flush()
}

func newClusterCapabilitiesCmd() *cobra.Command {
	var refresh bool
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "capabilities",
		Short: "Inspect container runtime, RDMA/RoCE interconnect, and OS baseline across cluster nodes (Enterprise)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClusterClient()
			if err != nil {
				return err
			}
			method, path := http.MethodGet, "/api/cluster/capabilities"
			if refresh {
				method, path = http.MethodPost, "/api/cluster/capabilities/refresh"
			}
			var out cluster.ClusterCapabilitiesView
			if err := c.do(method, path, nil, &out); err != nil {
				return err
			}
			if asJSON {
				return printJSON(out)
			}
			printClusterCapabilities(os.Stdout, out)
			return nil
		},
	}
	cmd.Flags().BoolVar(&refresh, "refresh", false, "force a fresh local capability probe (subject to 2s cooldown)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the raw JSON response")
	return cmd
}

func printClusterCapabilities(out io.Writer, view cluster.ClusterCapabilitiesView) {
	_, _ = fmt.Fprintf(out, "Nodes: %d total (%d online, %d probed)   Docker: %d ready   NVIDIA Runtime: %d ready   RDMA: %d ready   Interconnect: %s\n\n",
		view.Summary.TotalNodes,
		view.Summary.OnlineNodes,
		view.Summary.ProbedNodes,
		view.Summary.DockerReadyNodes,
		view.Summary.NVIDIARuntimeReadyNodes,
		view.Summary.RDMAReadyNodes,
		view.Summary.RecommendedInterconnect,
	)
	w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "NODE\tARCH\tGPU/MEM\tDOCKER\tINTERCONNECT\tOS BASELINE")
	for _, n := range view.Nodes {
		name := n.Name
		if n.Local {
			name += " (this node)"
		} else if !n.Online {
			name += " (offline)"
		}
		arch := "-"
		if n.OS != "" && n.Arch != "" {
			arch = n.OS + "/" + n.Arch
		} else if n.Arch != "" {
			arch = n.Arch
		}
		gpuMem := "-"
		if n.GPUName != "" {
			gpuMem = n.GPUName
			if n.GPUCount > 1 {
				gpuMem = fmt.Sprintf("%s x%d", gpuMem, n.GPUCount)
			}
			if n.VRAMTotal > 0 {
				tag := ""
				if n.UnifiedMem {
					tag = " UMA"
				}
				gpuMem = fmt.Sprintf("%s (%.1f/%.1f GiB%s)", gpuMem, float64(n.VRAMFree)/(1<<30), float64(n.VRAMTotal)/(1<<30), tag)
			}
		}
		if n.Capabilities == nil {
			reason := n.Reason
			if reason == "" {
				reason = "-"
			}
			_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\t-\t-\n", name, arch, gpuMem, reason)
			continue
		}
		caps := n.Capabilities
		_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n",
			name,
			arch,
			gpuMem,
			formatDockerSummary(caps.Docker),
			formatInterconnectSummary(caps.Network),
			formatOSBaselineSummary(caps.OSBaseline),
		)
	}
	_ = w.Flush()
}

func formatDockerSummary(d cluster.DockerCapability) string {
	if !d.Installed {
		return "not installed"
	}
	if !d.Ready() {
		if d.Error != "" {
			return "unavailable (" + d.Error + ")"
		}
		return "unavailable"
	}
	ver := d.Version
	if ver == "" {
		ver = "ready"
	}
	switch {
	case d.NVIDIARuntime && d.NVIDIACDI:
		return ver + " + nvidia/cdi"
	case d.NVIDIARuntime:
		return ver + " + nvidia"
	case d.NVIDIACDI:
		return ver + " + cdi"
	case d.NVIDIAToolkit:
		return ver + " + nvidia-toolkit"
	case d.ROCMAvailable:
		return ver + " + rocm"
	default:
		return ver + " (no gpu runtime)"
	}
}

func formatInterconnectSummary(n cluster.NetworkCapabilities) string {
	if n.RDMAReady() {
		kind := "RoCEv2"
		if n.InfiniBandAvailable {
			kind = "IB"
		}
		seen := map[string]bool{}
		var totalLinkDowned uint64
		for _, dev := range n.RDMADevices {
			if strings.EqualFold(dev.State, "ACTIVE") && dev.GIDValid && dev.Name != "" {
				seen[dev.Name] = true
				totalLinkDowned += dev.LinkDowned
			}
		}
		count := len(seen)
		if count == 0 {
			count = len(n.RDMADevices)
		}
		detail := fmt.Sprintf("%d dev", count)
		if totalLinkDowned > 0 {
			detail += fmt.Sprintf(", link_downed=%d", totalLinkDowned)
		}
		if n.MaxLinkMbps >= 1000 {
			return fmt.Sprintf("%dGbE %s (%s)", n.MaxLinkMbps/1000, kind, detail)
		}
		return fmt.Sprintf("%s (%s)", kind, detail)
	}
	if n.MaxLinkMbps >= 1000 {
		return fmt.Sprintf("%dGbE", n.MaxLinkMbps/1000)
	}
	if len(n.Interfaces) > 0 {
		return fmt.Sprintf("%d nic(s)", len(n.Interfaces))
	}
	return "-"
}

func formatOSBaselineSummary(o cluster.OSBaselineInfo) string {
	if !o.Applicable {
		return "n/a"
	}
	var parts []string
	if o.MemlockUnlimited {
		parts = append(parts, "memlock=unlimited")
	} else if o.MemlockLimitBytes > 0 {
		parts = append(parts, fmt.Sprintf("memlock=%dMiB", o.MemlockLimitBytes>>20))
	}
	if o.ShmTotalBytes > 0 {
		parts = append(parts, fmt.Sprintf("shm=%.1fGiB", float64(o.ShmTotalBytes)/(1<<30)))
	}
	if o.SwapUsedBytes >= 1<<30 {
		parts = append(parts, fmt.Sprintf("swap=%.1fGiB", float64(o.SwapUsedBytes)/(1<<30)))
	}
	if o.GPUUnifiedMemory {
		parts = append(parts, "UMA")
	}
	if o.NVIDIADriverVersion != "" {
		parts = append(parts, "drv="+o.NVIDIADriverVersion)
	}
	if o.BootID != "" {
		short := o.BootID
		if len(short) > 8 {
			short = short[:8]
		}
		parts = append(parts, "boot="+short)
	}
	if len(parts) == 0 {
		return "ok"
	}
	return strings.Join(parts, ", ")
}

func newClusterDiscoveredCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "discovered",
		Short: "List unpaired nodes seen on the network",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClusterClient()
			if err != nil {
				return err
			}
			var out struct {
				Nodes []cluster.DiscoveredView `json:"nodes"`
			}
			if err := c.do(http.MethodGet, "/api/cluster/discovered", nil, &out); err != nil {
				return err
			}
			if asJSON {
				return printJSON(out.Nodes)
			}
			if len(out.Nodes) == 0 {
				fmt.Println("No unpaired nodes seen. Nodes announce themselves over multicast DNS; on networks without multicast set CSGHUB_LITE_CLUSTER_SEEDS or pass --address to 'cluster invite'.")
				return nil
			}
			w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
			fmt.Fprintln(w, "NAME\tADDRESS\tVERSION\tCLUSTER\tSEEN\tUUID")
			for _, n := range out.Nodes {
				clusterCol := "-"
				if n.ClusterUUID != "" {
					clusterCol = "other cluster"
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s ago\t%s\n", n.Name, n.Addr, n.Version, clusterCol, time.Since(n.Seen).Round(time.Second), n.UUID)
			}
			return w.Flush()
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the raw JSON list")
	return cmd
}

func newClusterInviteCmd() *cobra.Command {
	var address string
	cmd := &cobra.Command{
		Use:   "invite <node-uuid> <code>",
		Short: "Invite a discovered node using the admission code shown on it",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClusterClient()
			if err != nil {
				return err
			}
			var out cluster.NodeView
			if err := c.do(http.MethodPost, "/api/cluster/invite", map[string]string{"uuid": args[0], "code": args[1], "address": address}, &out); err != nil {
				return err
			}
			fmt.Printf("Invited %s (%s).\n", out.Name, out.UUID)
			return nil
		},
	}
	cmd.Flags().StringVar(&address, "address", "", "cluster endpoint (host or host:port) when the node was not discovered")
	return cmd
}

func newClusterRemoveCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "remove <node-uuid|name>",
		Short: "Remove a member from the cluster",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClusterClient()
			if err != nil {
				return err
			}
			id, err := c.resolveNode(args[0])
			if err != nil {
				return err
			}
			if err := c.do(http.MethodDelete, "/api/cluster/nodes/"+id, nil, nil); err != nil {
				return err
			}
			fmt.Printf("Removed %s.\n", args[0])
			return nil
		},
	}
}

// resolveNode accepts a uuid, a uuid prefix or a unique member name.
func (c *clusterClient) resolveNode(ref string) (string, error) {
	v, err := c.view()
	if err != nil {
		return "", err
	}
	ref = strings.TrimSpace(ref)
	var matches []string
	for _, m := range v.Members {
		if m.UUID == ref {
			return m.UUID, nil
		}
		if strings.HasPrefix(m.UUID, ref) || strings.EqualFold(m.Name, ref) {
			matches = append(matches, m.UUID)
		}
	}
	switch len(matches) {
	case 1:
		return matches[0], nil
	case 0:
		return "", fmt.Errorf("no member matches %q", ref)
	default:
		return "", fmt.Errorf("%q matches %d members; use the full uuid", ref, len(matches))
	}
}

func newClusterModelsCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "models",
		Short: "Show which nodes hold which models",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClusterClient()
			if err != nil {
				return err
			}
			var out struct {
				Models []cluster.ClusterModel `json:"models"`
			}
			if err := c.do(http.MethodGet, "/api/cluster/models", nil, &out); err != nil {
				return err
			}
			if asJSON {
				return printJSON(out.Models)
			}
			w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
			fmt.Fprintln(w, "MODEL\tSIZE\tNODES (● loaded, ○ present, ✕ offline)")
			for _, m := range out.Models {
				var cells []string
				for _, n := range m.Nodes {
					mark := "○"
					switch {
					case !n.Online:
						mark = "✕"
					case n.Loaded:
						mark = "●"
					}
					cells = append(cells, mark+" "+n.Name)
				}
				fmt.Fprintf(w, "%s\t%.1f GB\t%s\n", m.ID, float64(m.Size)/(1<<30), strings.Join(cells, "  "))
			}
			return w.Flush()
		},
	}
	cmd.AddCommand(newDownloadStartCmd(true), newNodeModelAction("unload"), newNodeModelAction("delete"))
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the raw JSON list")
	return cmd
}

func newClusterSyncCmd() *cobra.Command {
	var all bool
	var nodes []string
	cmd := &cobra.Command{
		Use:   "sync <model>",
		Short: "Have members download a model from their own model source",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClusterClient()
			if err != nil {
				return err
			}
			body := map[string]any{"model": args[0]}
			switch {
			case all || len(nodes) == 0:
				body["nodes"] = "all"
			default:
				var ids []string
				for _, n := range nodes {
					id, err := c.resolveNode(n)
					if err != nil {
						return err
					}
					ids = append(ids, id)
				}
				body["nodes"] = ids
			}
			var out struct {
				Model   string               `json:"model"`
				Results []cluster.SyncResult `json:"results"`
			}
			if err := c.do(http.MethodPost, "/api/cluster/models/sync", body, &out); err != nil {
				return err
			}
			for _, r := range out.Results {
				switch {
				case r.Skipped != "":
					fmt.Printf("%s: skipped (%s)\n", r.NodeName, r.Skipped)
				case r.Error != "":
					fmt.Printf("%s: error: %s\n", r.NodeName, r.Error)
				default:
					fmt.Printf("%s: download started\n", r.NodeName)
				}
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&all, "all", false, "sync to every member (default when no --node is given)")
	cmd.Flags().StringArrayVar(&nodes, "node", nil, "member uuid or name to sync to (repeatable)")
	return cmd
}

func newClusterExplainCmd() *cobra.Command {
	var promptTokens, maxTokens int
	cmd := &cobra.Command{
		Use:   "explain <model>",
		Short: "Show how the scheduler would place a request for a model",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClusterClient()
			if err != nil {
				return err
			}
			var ex cluster.Explain
			path := fmt.Sprintf("/api/cluster/explain?model=%s&prompt_tokens=%d&max_tokens=%d", urlQueryEscape(args[0]), promptTokens, maxTokens)
			if err := c.do(http.MethodGet, path, nil, &ex); err != nil {
				return err
			}
			for _, cand := range ex.Candidates {
				name := cand.Name
				if cand.Local {
					name += " (this node)"
				}
				if !cand.Eligible {
					fmt.Printf("  -  %-24s excluded: %s\n", name, cand.Excluded)
					continue
				}
				extra := ""
				if cand.Affinity {
					extra = " [affinity]"
				}
				fmt.Printf("%3d. %-24s ~%.1fs%s\n", cand.Rank, name, cand.Seconds, extra)
				for _, f := range cand.Factors {
					fmt.Printf("       - %s\n", f)
				}
			}
			if len(ex.Order) == 0 {
				fmt.Println("No node can serve this model right now.")
			}
			return nil
		},
	}
	cmd.Flags().IntVar(&promptTokens, "prompt-tokens", 512, "assumed prompt length")
	cmd.Flags().IntVar(&maxTokens, "max-tokens", 256, "assumed completion length")
	return cmd
}

func newClusterToggleCmd(use, path, short string) *cobra.Command {
	return &cobra.Command{
		Use:   use,
		Short: short,
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClusterClient()
			if err != nil {
				return err
			}
			var v cluster.ClusterView
			if err := c.do(http.MethodPost, path, nil, &v); err != nil {
				return err
			}
			if v.Active {
				fmt.Printf("Cluster networking is on (listening on port %d).\n", v.Node.ClusterPort)
			} else {
				fmt.Println("Cluster networking is off; this node is dormant.")
			}
			return nil
		},
	}
}

func newClusterStateCmd(use string, state cluster.NodeState, short string) *cobra.Command {
	return &cobra.Command{
		Use:   use,
		Short: short,
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClusterClient()
			if err != nil {
				return err
			}
			v, err := c.view()
			if err != nil {
				return err
			}
			var out cluster.Settings
			if err := c.do(http.MethodPost, "/api/cluster/nodes/"+v.Node.UUID+"/state", map[string]string{"state": string(state)}, &out); err != nil {
				return err
			}
			fmt.Printf("Node state is now %s.\n", out.State)
			return nil
		},
	}
}

func urlQueryEscape(s string) string {
	r := strings.NewReplacer("%", "%25", "&", "%26", "+", "%2B", " ", "%20", "#", "%23", "?", "%3F")
	return r.Replace(s)
}
