package cli

import (
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/opencsgs/csglite/ee/cluster"
	"github.com/spf13/cobra"
)

func newClusterDistributedCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "distributed",
		Aliases: []string{"dist"},
		Short:   "Manage multi-node Docker containerized distributed deployments [EE]",
		Long: strings.Join([]string{
			"Orchestrate 1/2/4/8-node (arbitrary N) Docker containerized inference groups",
			"using vLLM or SGLang over direct GPU and RoCEv2/InfiniBand/Ethernet interconnects.",
			"",
			"Examples:",
			"  csghub-lite cluster dist preflight --name ds4 --engine vllm --image vllm/vllm-openai:latest --model-source local_path --local-path /models/qwen --nodes <u1>,<u2> --tp 2",
			"  csghub-lite cluster dist create --name ds4 --engine vllm --image vllm/vllm-openai:latest --model-source registry --model Qwen/Qwen3-8B --nodes <u1>,<u2> --tp 2",
			"  csghub-lite cluster dist ls",
			"  csghub-lite cluster dist logs <id> --tail 100",
			"  csghub-lite cluster dist publish <id> --service-model deepseek-v4.1",
			"  csghub-lite cluster dist stop <id>",
			"  csghub-lite cluster dist rm <id>",
		}, "\n"),
	}
	cmd.AddCommand(
		newClusterDistPreflightCmd(),
		newClusterDistCreateCmd(),
		newClusterDistListCmd(),
		newClusterDistShowCmd(),
		newClusterDistLogsCmd(),
		newClusterDistStartCmd(),
		newClusterDistStopCmd(),
		newClusterDistRemoveCmd(),
		newClusterDistPublishCmd(),
	)
	return cmd
}

type distSpecFlags struct {
	name            string
	engine          string
	vllmMode        string
	kind            string
	nodes           string
	tp              int
	pp              int
	gpuMem          float64
	servePort       int
	distPort        int
	readyTimeout    time.Duration
	autoRecover     bool
	privileged      bool
	servedModel     string
	imageRef        string
	imageSource     string
	imageURL        string
	imageSourceNode string
	pullPolicy      string
	registryUser    string
	registryPass    string
	registryToken   string
	modelSource     string
	modelRepo       string
	artifactSource  string
	revision        string
	modelBaseURL    string
	modelArchiveURL string
	modelSourceNode string
	localPath       string
	modelAuthToken  string
	extraEnv        []string
	extraArgs       []string
	desired         string
	jsonOutput      bool
}

func bindDistSpecFlags(cmd *cobra.Command, f *distSpecFlags, includeCreateOnly bool) {
	cmd.Flags().StringVar(&f.name, "name", "", "Deployment name")
	cmd.Flags().StringVar(&f.engine, "engine", "vllm", "Inference engine: vllm or sglang")
	cmd.Flags().StringVar(&f.vllmMode, "vllm-mode", "auto", "vLLM multi-node mode: auto, ray, or headless")
	cmd.Flags().StringVar(&f.kind, "kind", "chat", "Serving kind: chat or embedding")
	cmd.Flags().StringVar(&f.nodes, "nodes", "", "Comma-separated ordered node UUIDs (first is Head Rank 0)")
	cmd.Flags().IntVar(&f.tp, "tp", 0, "Tensor parallel size (defaults to node count)")
	cmd.Flags().IntVar(&f.pp, "pp", 1, "Pipeline parallel size")
	cmd.Flags().Float64Var(&f.gpuMem, "gpu-mem", 0, "Optional GPU memory utilization fraction (0.05..0.98)")
	cmd.Flags().IntVar(&f.servePort, "serve-port", 0, "Head loopback HTTP port (0 = auto)")
	cmd.Flags().IntVar(&f.distPort, "dist-port", 0, "Multi-node coordination port (0 = auto)")
	cmd.Flags().DurationVar(&f.readyTimeout, "ready-timeout", 30*time.Minute, "Container readiness timeout (e.g. 30m, 1h)")
	cmd.Flags().BoolVar(&f.autoRecover, "auto-recover", true, "Automatically recover the group after a node reboot")
	cmd.Flags().BoolVar(&f.privileged, "privileged", false, "Run containers with --privileged (opt-in only)")
	cmd.Flags().StringVar(&f.servedModel, "served-model", "", "Optional internal served model name")
	cmd.Flags().StringVar(&f.imageRef, "image", "", "Docker image reference")
	cmd.Flags().StringVar(&f.imageSource, "image-source", "registry", "Image source: registry, http_archive, peer, or local")
	cmd.Flags().StringVar(&f.imageURL, "image-url", "", "HTTP(S) archive URL when --image-source=http_archive")
	cmd.Flags().StringVar(&f.imageSourceNode, "image-source-node", "", "Source node UUID when --image-source=peer")
	cmd.Flags().StringVar(&f.pullPolicy, "pull-policy", "", "Pull policy: if_not_present, always, or never")
	cmd.Flags().StringVar(&f.modelSource, "model-source", "registry", "Model source: registry, custom_url, peer, or local_path")
	cmd.Flags().StringVar(&f.modelRepo, "model", "", "Model repository (namespace/name)")
	cmd.Flags().StringVar(&f.artifactSource, "artifact-source", "opencsg", "Model registry: opencsg, huggingface, or modelscope")
	cmd.Flags().StringVar(&f.revision, "revision", "", "Optional model revision")
	cmd.Flags().StringVar(&f.modelBaseURL, "model-base-url", "", "Custom mirror base URL when --model-source=custom_url")
	cmd.Flags().StringVar(&f.modelArchiveURL, "model-url", "", "HTTP(S) archive or manifest URL when --model-source=custom_url")
	cmd.Flags().StringVar(&f.modelSourceNode, "model-source-node", "", "Source node UUID when --model-source=peer")
	cmd.Flags().StringVar(&f.localPath, "local-path", "", "Whitelisted local directory path when --model-source=local_path")
	cmd.Flags().StringArrayVar(&f.extraEnv, "env", nil, "Extra container environment variable KEY=VALUE (repeatable)")
	cmd.Flags().StringArrayVar(&f.extraArgs, "arg", nil, "Extra engine CLI argument (repeatable)")
	cmd.Flags().BoolVar(&f.jsonOutput, "json", false, "Output raw JSON")
	if includeCreateOnly {
		cmd.Flags().StringVar(&f.desired, "desired", "running", "Initial state: running or stopped")
		cmd.Flags().StringVar(&f.registryUser, "registry-user", "", "Transient private registry username (not persisted)")
		cmd.Flags().StringVar(&f.registryPass, "registry-password", "", "Transient private registry password (not persisted)")
		cmd.Flags().StringVar(&f.registryToken, "registry-token", "", "Transient private registry bearer token (not persisted)")
		cmd.Flags().StringVar(&f.modelAuthToken, "model-token", "", "Transient private model source token (not persisted)")
	}
}

func (f *distSpecFlags) toSpec() (cluster.DistributedDeploymentSpec, error) {
	var nodes []cluster.DistributedNodeRole
	for i, part := range strings.Split(f.nodes, ",") {
		u := strings.TrimSpace(part)
		if u == "" {
			continue
		}
		nodes = append(nodes, cluster.DistributedNodeRole{NodeUUID: u, Rank: i})
	}
	envMap := map[string]string{}
	for _, kv := range f.extraEnv {
		eq := strings.IndexByte(kv, '=')
		if eq <= 0 {
			return cluster.DistributedDeploymentSpec{}, fmt.Errorf("invalid --env %q: expected KEY=VALUE", kv)
		}
		envMap[strings.TrimSpace(kv[:eq])] = kv[eq+1:]
	}
	ar := f.autoRecover
	spec := cluster.DistributedDeploymentSpec{
		Name:                 f.name,
		Engine:               f.engine,
		VLLMMode:             f.vllmMode,
		Kind:                 f.kind,
		Nodes:                nodes,
		TensorParallelSize:   f.tp,
		PipelineParallelSize: f.pp,
		GPUMemoryUtilization: f.gpuMem,
		ServePort:            f.servePort,
		DistPort:             f.distPort,
		ReadyTimeoutSeconds:  int(f.readyTimeout.Seconds()),
		AutoRecover:          &ar,
		Privileged:           f.privileged,
		ExtraEnv:             envMap,
		ExtraArgs:            f.extraArgs,
		ServedModelName:      f.servedModel,
		Image: cluster.DistributedImageSpec{
			Ref:            f.imageRef,
			SourceType:     f.imageSource,
			ArchiveURL:     f.imageURL,
			SourceNodeUUID: f.imageSourceNode,
			PullPolicy:     f.pullPolicy,
		},
		Model: cluster.DistributedModelSpec{
			SourceType:     f.modelSource,
			Repository:     f.modelRepo,
			ArtifactSource: f.artifactSource,
			Revision:       f.revision,
			CustomBaseURL:  f.modelBaseURL,
			ArchiveURL:     f.modelArchiveURL,
			SourceNodeUUID: f.modelSourceNode,
			LocalPath:      f.localPath,
		},
	}
	return spec, nil
}

func (f *distSpecFlags) toRegistryAuth() *cluster.DistributedRegistryAuth {
	if f.registryUser == "" && f.registryPass == "" && f.registryToken == "" {
		return nil
	}
	return &cluster.DistributedRegistryAuth{
		Username: f.registryUser,
		Password: f.registryPass,
		Token:    f.registryToken,
	}
}

func newClusterDistPreflightCmd() *cobra.Command {
	var f distSpecFlags
	cmd := &cobra.Command{
		Use:   "preflight",
		Short: "Run live multi-node preflight and interconnect reachability checks",
		RunE: func(cmd *cobra.Command, _ []string) error {
			spec, err := f.toSpec()
			if err != nil {
				return err
			}
			c, err := newClusterClient()
			if err != nil {
				return err
			}
			var resp cluster.DistributedPreflightResponse
			if err := c.do(http.MethodPost, "/api/cluster/distributed-deployments/preflight", spec, &resp); err != nil {
				return err
			}
			if f.jsonOutput {
				return printJSON(resp)
			}
			printDistributedPreflight(resp)
			if !resp.OK {
				return fmt.Errorf("preflight failed")
			}
			return nil
		},
	}
	bindDistSpecFlags(cmd, &f, false)
	return cmd
}

func newClusterDistCreateCmd() *cobra.Command {
	var f distSpecFlags
	cmd := &cobra.Command{
		Use:   "create",
		Short: "Create and launch a distributed container deployment",
		RunE: func(cmd *cobra.Command, _ []string) error {
			spec, err := f.toSpec()
			if err != nil {
				return err
			}
			c, err := newClusterClient()
			if err != nil {
				return err
			}
			req := cluster.DistributedCreateRequest{
				DistributedDeploymentSpec: spec,
				Desired:                   f.desired,
				RegistryAuth:              f.toRegistryAuth(),
				ModelAuthToken:            f.modelAuthToken,
			}
			var dep cluster.DistributedDeployment
			if err := c.do(http.MethodPost, "/api/cluster/distributed-deployments", req, &dep); err != nil {
				return err
			}
			if f.jsonOutput {
				return printJSON(dep)
			}
			_, _ = fmt.Fprintf(os.Stdout, "Created distributed deployment %s (%s) [%s, %d node(s), phase=%s]\n",
				dep.Name, dep.ID, dep.Spec.Engine, len(dep.Spec.Nodes), dep.Status.Phase)
			return nil
		},
	}
	bindDistSpecFlags(cmd, &f, true)
	return cmd
}

func newClusterDistListCmd() *cobra.Command {
	var jsonOut, includeDeleted bool
	cmd := &cobra.Command{
		Use:     "ls",
		Aliases: []string{"list"},
		Short:   "List distributed container deployments",
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := newClusterClient()
			if err != nil {
				return err
			}
			path := "/api/cluster/distributed-deployments"
			if includeDeleted {
				path += "?include_deleted=true"
			}
			var resp struct {
				Deployments []cluster.DistributedDeployment `json:"deployments"`
				Assignments []cluster.DistributedAssignment `json:"assignments"`
			}
			if err := c.do(http.MethodGet, path, nil, &resp); err != nil {
				return err
			}
			if jsonOut {
				return printJSON(resp)
			}
			if len(resp.Deployments) == 0 {
				_, _ = fmt.Fprintln(os.Stdout, "No distributed deployments found.")
				return nil
			}
			tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
			_, _ = fmt.Fprintln(tw, "ID\tNAME\tENGINE\tTOPOLOGY\tINTERCONNECT\tPHASE\tDETAIL")
			for _, d := range resp.Deployments {
				topo := fmt.Sprintf("%dN TP=%d PP=%d", len(d.Spec.Nodes), d.Spec.TensorParallelSize, d.Spec.PipelineParallelSize)
				inter := d.Status.InterconnectKind
				if inter == "" {
					inter = "-"
				}
				detail := d.Status.Error
				if detail == "" {
					detail = d.Status.Detail
				}
				_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", d.ID, d.Name, d.Spec.Engine, topo, inter, d.Status.Phase, detail)
			}
			return tw.Flush()
		},
	}
	cmd.Flags().BoolVar(&jsonOut, "json", false, "Output raw JSON")
	cmd.Flags().BoolVar(&includeDeleted, "all", false, "Include deleted tombstones")
	return cmd
}

func newClusterDistShowCmd() *cobra.Command {
	var jsonOut bool
	cmd := &cobra.Command{
		Use:   "show <id>",
		Short: "Show details and per-node progress of a distributed deployment",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClusterClient()
			if err != nil {
				return err
			}
			var d cluster.DistributedDeployment
			if err := c.do(http.MethodGet, "/api/cluster/distributed-deployments/"+url.PathEscape(args[0]), nil, &d); err != nil {
				return err
			}
			if jsonOut {
				return printJSON(d)
			}
			_, _ = fmt.Fprintf(os.Stdout, "ID:           %s\nModel ID:     %s\nName:         %s\nEngine:       %s (vllm_mode=%s, kind=%s)\nTopology:     %d node(s), TP=%d, PP=%d\nImage:        %s (%s, pull=%s)\nModel:        %s (%s)\nPhase:        %s (desired=%s, gen=%d)\nInterconnect: %s (head=%s, serve_port=%d, dist_port=%d)\n",
				d.ID, d.ModelID(), d.Name, d.Spec.Engine, d.Spec.VLLMMode, d.Spec.Kind,
				len(d.Spec.Nodes), d.Spec.TensorParallelSize, d.Spec.PipelineParallelSize,
				d.Spec.Image.Ref, d.Spec.Image.SourceType, d.Spec.Image.PullPolicy,
				d.Spec.Model.SourceType, firstNonEmpty(d.Spec.Model.Repository, d.Spec.Model.LocalPath, d.Spec.Model.ArchiveURL),
				d.Status.Phase, d.Desired, d.Generation,
				firstNonEmpty(d.Status.InterconnectKind, "-"), firstNonEmpty(d.Status.HeadInterconnectIP, "-"), d.Status.HeadServePort, d.Status.DistPort)
			if d.Status.Error != "" {
				_, _ = fmt.Fprintf(os.Stdout, "Error:        %s\n", d.Status.Error)
			}
			tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
			_, _ = fmt.Fprintln(tw, "\nRANK\tROLE\tNODE\tPHASE\tIP\tPROGRESS\tDETAIL")
			for _, nr := range d.Spec.Nodes {
				ns := d.Status.Nodes[nr.NodeUUID]
				detail := ns.Error
				if detail == "" {
					detail = ns.Detail
				}
				progress := "-"
				if ns.TotalBytes > 0 {
					pct := int(float64(ns.CompletedBytes) * 100 / float64(ns.TotalBytes))
					progress = fmt.Sprintf("%d%% (%.1f/%.1f GiB)", pct, float64(ns.CompletedBytes)/(1<<30), float64(ns.TotalBytes)/(1<<30))
					if ns.SpeedBytesPerSec > 0 {
						progress += fmt.Sprintf(" %.1f MB/s", float64(ns.SpeedBytesPerSec)/1e6)
					}
				}
				_, _ = fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\t%s\t%s\n", nr.Rank, ns.Role, firstNonEmpty(ns.NodeName, nr.NodeUUID), ns.Phase, firstNonEmpty(ns.InterconnectIP, "-"), progress, detail)
			}
			return tw.Flush()
		},
	}
	cmd.Flags().BoolVar(&jsonOut, "json", false, "Output raw JSON")
	return cmd
}

func newClusterDistLogsCmd() *cobra.Command {
	var nodeUUID string
	var tail int
	var jsonOut bool
	cmd := &cobra.Command{
		Use:   "logs <id>",
		Short: "Fetch aggregated redacted container logs across participating nodes",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClusterClient()
			if err != nil {
				return err
			}
			q := url.Values{}
			if nodeUUID != "" {
				q.Set("node", nodeUUID)
			}
			if tail > 0 {
				q.Set("tail", fmt.Sprintf("%d", tail))
			}
			endpoint := "/api/cluster/distributed-deployments/" + url.PathEscape(args[0]) + "/logs"
			if enc := q.Encode(); enc != "" {
				endpoint += "?" + enc
			}
			var resp cluster.DistributedLogsResponse
			if err := c.do(http.MethodGet, endpoint, nil, &resp); err != nil {
				return err
			}
			if jsonOut {
				return printJSON(resp)
			}
			for _, nl := range resp.Nodes {
				_, _ = fmt.Fprintf(os.Stdout, "=== [%s rank=%d %s] ===\n", nl.Role, nl.Rank, firstNonEmpty(nl.NodeName, nl.NodeUUID))
				if nl.Error != "" {
					_, _ = fmt.Fprintf(os.Stdout, "(error: %s)\n", nl.Error)
					continue
				}
				for _, line := range nl.Lines {
					_, _ = fmt.Fprintln(os.Stdout, line)
				}
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&nodeUUID, "node", "", "Filter to one node UUID")
	cmd.Flags().IntVar(&tail, "tail", 200, "Number of lines per node (1..2000)")
	cmd.Flags().BoolVar(&jsonOut, "json", false, "Output raw JSON")
	return cmd
}

func newClusterDistStartCmd() *cobra.Command {
	var user, pass, regToken, modelToken string
	cmd := &cobra.Command{
		Use:   "start <id>",
		Short: "Start a stopped or failed distributed deployment",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClusterClient()
			if err != nil {
				return err
			}
			var req cluster.DistributedStartRequest
			if user != "" || pass != "" || regToken != "" {
				req.RegistryAuth = &cluster.DistributedRegistryAuth{Username: user, Password: pass, Token: regToken}
			}
			req.ModelAuthToken = modelToken
			var d cluster.DistributedDeployment
			if err := c.do(http.MethodPost, "/api/cluster/distributed-deployments/"+url.PathEscape(args[0])+"/start", req, &d); err != nil {
				return err
			}
			_, _ = fmt.Fprintf(os.Stdout, "Started distributed deployment %s (%s), phase=%s\n", d.Name, d.ID, d.Status.Phase)
			return nil
		},
	}
	cmd.Flags().StringVar(&user, "registry-user", "", "Transient private registry username")
	cmd.Flags().StringVar(&pass, "registry-password", "", "Transient private registry password")
	cmd.Flags().StringVar(&regToken, "registry-token", "", "Transient private registry token")
	cmd.Flags().StringVar(&modelToken, "model-token", "", "Transient private model token")
	return cmd
}

func newClusterDistStopCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "stop <id>",
		Short: "Gracefully stop all containers in a distributed deployment",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClusterClient()
			if err != nil {
				return err
			}
			var d cluster.DistributedDeployment
			if err := c.do(http.MethodPost, "/api/cluster/distributed-deployments/"+url.PathEscape(args[0])+"/stop", nil, &d); err != nil {
				return err
			}
			_, _ = fmt.Fprintf(os.Stdout, "Stopping distributed deployment %s (%s), phase=%s\n", d.Name, d.ID, d.Status.Phase)
			return nil
		},
	}
}

func newClusterDistRemoveCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "rm <id>",
		Aliases: []string{"delete"},
		Short:   "Stop and delete a distributed deployment and its container caches",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClusterClient()
			if err != nil {
				return err
			}
			var d cluster.DistributedDeployment
			if err := c.do(http.MethodDelete, "/api/cluster/distributed-deployments/"+url.PathEscape(args[0]), nil, &d); err != nil {
				return err
			}
			_, _ = fmt.Fprintf(os.Stdout, "Deleting distributed deployment %s (%s), phase=%s\n", d.Name, d.ID, d.Status.Phase)
			return nil
		},
	}
}

func newClusterDistPublishCmd() *cobra.Command {
	var serviceModel, poolName string
	var weight, priority int
	var jsonOut bool
	cmd := &cobra.Command{
		Use:   "publish <id>",
		Short: "Publish or merge a distributed deployment into an AI Gateway Provider Pool",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClusterClient()
			if err != nil {
				return err
			}
			req := cluster.DistributedPublishRequest{
				ServiceModel: serviceModel,
				PoolName:     poolName,
				Weight:       weight,
				Priority:     priority,
			}
			var resp cluster.DistributedPublishResponse
			if err := c.do(http.MethodPost, "/api/cluster/distributed-deployments/"+url.PathEscape(args[0])+"/publish", req, &resp); err != nil {
				return err
			}
			if jsonOut {
				return printJSON(resp)
			}
			action := "Published"
			if resp.AlreadyAdded {
				action = "Already published"
			} else if resp.Merged {
				action = "Merged into existing pool"
			}
			_, _ = fmt.Fprintf(os.Stdout, "%s: pool=%s service_model=%s policy=%s members=%d\n",
				action, resp.PoolName, resp.ServiceModel, resp.Policy, resp.MemberCount)
			return nil
		},
	}
	cmd.Flags().StringVar(&serviceModel, "service-model", "", "Public AI Gateway model service ID")
	cmd.Flags().StringVar(&poolName, "pool-name", "", "Optional Provider Pool display name")
	cmd.Flags().IntVar(&weight, "weight", 100, "Load-balancing weight")
	cmd.Flags().IntVar(&priority, "priority", 1, "Routing priority")
	cmd.Flags().BoolVar(&jsonOut, "json", false, "Output raw JSON")
	return cmd
}

func printDistributedPreflight(resp cluster.DistributedPreflightResponse) {
	status := "PASS"
	if !resp.OK {
		status = "FAIL"
	}
	_, _ = fmt.Fprintf(os.Stdout, "Preflight: %s (interconnect=%s, head_ip=%s, serve_port=%d, dist_port=%d)\n",
		status, firstNonEmpty(resp.InterconnectKind, "-"), firstNonEmpty(resp.HeadInterconnectIP, "-"), resp.ServePort, resp.DistPort)
	for _, c := range resp.Checks {
		_, _ = fmt.Fprintf(os.Stdout, "  [%-4s] %-20s %s\n", strings.ToUpper(c.Status), c.Name, c.Message)
	}
	for _, n := range resp.Nodes {
		_, _ = fmt.Fprintf(os.Stdout, "\nNode rank=%d (%s) %s [ok=%v]:\n", n.Rank, n.Role, firstNonEmpty(n.NodeName, n.NodeUUID), n.OK)
		for _, c := range n.Checks {
			_, _ = fmt.Fprintf(os.Stdout, "  [%-4s] %-20s %s\n", strings.ToUpper(c.Status), c.Name, c.Message)
		}
	}
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
