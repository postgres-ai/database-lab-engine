/*
2026 © Postgres.ai
*/

package cloud

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	"gitlab.com/postgres-ai/database-lab/v3/pkg/models"
)

// InstanceType is one row of the instance matrix.
type InstanceType struct {
	Provider     models.CloudProvider `json:"provider"`
	Name         string               `json:"name"`
	Family       string               `json:"family"`
	Arch         models.CPUArch       `json:"arch"`
	VCPU         int                  `json:"vcpu"`
	MemoryGiB    int                  `json:"memoryGib"`
	LocalNVMeGiB int                  `json:"localNvmeGib,omitempty"`
}

// instanceMatrix lists the instance types Cloud DBLab is planned on. LocalNVMeGiB is set only
// for ephemeral instance-store disks; Hetzner's local disks are the root volume.
//
//nolint:mnd // instance sizes are data
var instanceMatrix = []InstanceType{
	{Provider: models.CloudAWS, Name: "m7i.2xlarge", Family: "m7i", Arch: models.ArchAMD64, VCPU: 8, MemoryGiB: 32},
	{Provider: models.CloudAWS, Name: "m7i.4xlarge", Family: "m7i", Arch: models.ArchAMD64, VCPU: 16, MemoryGiB: 64},
	{Provider: models.CloudAWS, Name: "m7g.2xlarge", Family: "m7g", Arch: models.ArchARM64, VCPU: 8, MemoryGiB: 32},
	{Provider: models.CloudAWS, Name: "m7g.4xlarge", Family: "m7g", Arch: models.ArchARM64, VCPU: 16, MemoryGiB: 64},
	{Provider: models.CloudAWS, Name: "r7g.2xlarge", Family: "r7g", Arch: models.ArchARM64, VCPU: 8, MemoryGiB: 64},
	{Provider: models.CloudAWS, Name: "i4i.2xlarge", Family: "i4i", Arch: models.ArchAMD64, VCPU: 8, MemoryGiB: 64, LocalNVMeGiB: 1875},
	{Provider: models.CloudAWS, Name: "i4i.4xlarge", Family: "i4i", Arch: models.ArchAMD64, VCPU: 16, MemoryGiB: 128, LocalNVMeGiB: 3750},
	{Provider: models.CloudAWS, Name: "i4g.2xlarge", Family: "i4g", Arch: models.ArchARM64, VCPU: 8, MemoryGiB: 64, LocalNVMeGiB: 1875},
	{Provider: models.CloudGCP, Name: "n2-standard-8", Family: "n2", Arch: models.ArchAMD64, VCPU: 8, MemoryGiB: 32},
	{Provider: models.CloudGCP, Name: "n2-highmem-8", Family: "n2", Arch: models.ArchAMD64, VCPU: 8, MemoryGiB: 64},
	{Provider: models.CloudGCP, Name: "n2-standard-8+lssd", Family: "n2", Arch: models.ArchAMD64, VCPU: 8, MemoryGiB: 32, LocalNVMeGiB: 1500},
	{Provider: models.CloudGCP, Name: "t2a-standard-8", Family: "t2a", Arch: models.ArchARM64, VCPU: 8, MemoryGiB: 32},
	{Provider: models.CloudGCP, Name: "t2a-standard-16", Family: "t2a", Arch: models.ArchARM64, VCPU: 16, MemoryGiB: 64},
	{Provider: models.CloudHetzner, Name: "cpx41", Family: "cpx", Arch: models.ArchAMD64, VCPU: 8, MemoryGiB: 16},
	{Provider: models.CloudHetzner, Name: "ccx33", Family: "ccx", Arch: models.ArchAMD64, VCPU: 8, MemoryGiB: 32},
	{Provider: models.CloudHetzner, Name: "cax31", Family: "cax", Arch: models.ArchARM64, VCPU: 8, MemoryGiB: 16},
	{Provider: models.CloudHetzner, Name: "cax41", Family: "cax", Arch: models.ArchARM64, VCPU: 16, MemoryGiB: 32},
}

// maxDiskTiB is the largest single durable volume per provider: EBS io2 Block Express and GCP
// Persistent Disk both stop at 64 TiB, Hetzner volumes at 10 TB.
//
//nolint:mnd // provider volume limits
var maxDiskTiB = map[models.CloudProvider]float64{models.CloudAWS: 64, models.CloudGCP: 64, models.CloudHetzner: 10}

// MaxDiskTiB returns the largest durable volume the provider offers.
func MaxDiskTiB(p models.CloudProvider) float64 {
	return maxDiskTiB[p]
}

// devicePrefix names durable data volumes by a stable path. GCP and Hetzner derive by-id links
// from the disk name; on AWS the provisioner adds the same kind of link with a udev rule, since
// Nitro NVMe enumeration order is not stable across boots.
var devicePrefix = map[models.CloudProvider]string{
	models.CloudAWS:     "/dev/disk/by-id/dblab-data-",
	models.CloudGCP:     "/dev/disk/by-id/google-dblab-data-",
	models.CloudHetzner: "/dev/disk/by-id/scsi-0HC_Volume_dblab-data-",
}

// InstanceMatrix returns the instances of a provider and architecture; empty values match all.
func InstanceMatrix(provider models.CloudProvider, arch models.CPUArch) []InstanceType {
	var out []InstanceType

	for _, it := range instanceMatrix {
		if (provider == "" || it.Provider == provider) && (arch == "" || it.Arch == arch) {
			out = append(out, it)
		}
	}

	return out
}

// SelectInstance picks the smallest instance that satisfies the profile.
func SelectInstance(p models.CloudProfileConfig) (InstanceType, error) {
	needNVMe := p.NVMeMode == models.NVMeReseed || p.NVMeMode == models.NVMeL2ARCSLOG

	var candidates []InstanceType

	for _, it := range InstanceMatrix(p.Provider, p.Arch) {
		if it.VCPU < p.MinVCPU || it.MemoryGiB < p.MinMemoryGiB || needNVMe != (it.LocalNVMeGiB > 0) {
			continue
		}

		candidates = append(candidates, it)
	}

	if len(candidates) == 0 {
		return InstanceType{}, fmt.Errorf("no %s %s instance matches vcpu>=%d memory>=%dGiB nvme=%s",
			p.Provider, p.Arch, p.MinVCPU, p.MinMemoryGiB, p.NVMeMode)
	}

	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].VCPU != candidates[j].VCPU {
			return candidates[i].VCPU < candidates[j].VCPU
		}

		return candidates[i].MemoryGiB < candidates[j].MemoryGiB
	})

	return candidates[0], nil
}

// DockerPlatform returns the image platform for an architecture.
func DockerPlatform(arch models.CPUArch) string {
	return "linux/" + string(arch)
}

// NetworkTemplate is the private connectivity of an instance.
type NetworkTemplate struct {
	Mode      models.PrivateNetwork `json:"mode"`
	Resources []NetworkResource     `json:"resources"`
	// PublicIngress lists the ports exposed to the internet; it is always empty.
	PublicIngress []int    `json:"publicIngress"`
	Notes         []string `json:"notes"`
}

// NetworkResource is one cloud resource of a connectivity template.
type NetworkResource struct {
	Kind       string            `json:"kind"`
	Name       string            `json:"name"`
	Properties map[string]string `json:"properties"`
}

// AccessPolicy is how operators reach the instance; customers never receive SSH access.
type AccessPolicy struct {
	SSHAuthorizedKeys []string          `json:"sshAuthorizedKeys"`
	PasswordAuth      bool              `json:"passwordAuth"`
	Metadata          map[string]string `json:"metadata"`
	CloudInit         string            `json:"cloudInit"`
}

// ErrCustomerSSH is returned for any profile that would let a customer log in over SSH.
var ErrCustomerSSH = errors.New("cloud profiles must set noCustomerSsh: customer SSH keys are not supported")

const dblabAPIPort = "2345"

// GenerateNetworkTemplate builds the private connectivity resources for the profile's provider.
func GenerateNetworkTemplate(p models.CloudProfileConfig) (NetworkTemplate, error) {
	tpl := NetworkTemplate{Mode: p.PrivateNetwork, PublicIngress: []int{}, Notes: []string{}}

	switch {
	case p.PrivateNetwork == models.PrivateLink && p.Provider == models.CloudAWS:
		tpl.Resources = []NetworkResource{
			{Kind: "aws_lb", Name: "dblab-nlb", Properties: map[string]string{"load_balancer_type": "network", "internal": "true"}},
			{Kind: "aws_lb_listener", Name: "dblab-api", Properties: map[string]string{"port": dblabAPIPort, "protocol": "TCP"}},
			{Kind: "aws_vpc_endpoint_service", Name: "dblab", Properties: map[string]string{"acceptance_required": "true",
				"network_load_balancer_arns": "aws_lb.dblab-nlb.arn"}},
		}
		tpl.Notes = append(tpl.Notes, "the customer creates an interface endpoint in their vpc and we accept it")
	case p.PrivateNetwork == models.PrivatePSC && p.Provider == models.CloudGCP:
		tpl.Resources = []NetworkResource{
			{Kind: "google_compute_forwarding_rule", Name: "dblab-ilb", Properties: map[string]string{"load_balancing_scheme": "INTERNAL",
				"ports": dblabAPIPort}},
			{Kind: "google_compute_service_attachment", Name: "dblab", Properties: map[string]string{"connection_preference": "ACCEPT_MANUAL",
				"target_service": "google_compute_forwarding_rule.dblab-ilb.id"}},
		}
		tpl.Notes = append(tpl.Notes, "the customer creates a psc endpoint; vpc peering is the fallback when psc is unavailable")
	case p.PrivateNetwork == models.PrivateTunnel:
		tpl.Resources = []NetworkResource{
			{Kind: "wireguard_peer", Name: "dblab-tunnel", Properties: map[string]string{"direction": "outbound", "allowed_ips": "dblab api only",
				"listen_port": "none"}},
		}
		tpl.Notes = append(tpl.Notes, "the instance dials out; no inbound port is opened")
	case p.PrivateNetwork == models.PrivateLink, p.PrivateNetwork == models.PrivatePSC:
		return tpl, fmt.Errorf("%s is not available on %s; use %s", p.PrivateNetwork, p.Provider, supportedNetworks(p.Provider))
	default:
		return tpl, fmt.Errorf("unknown private network %q; use %s", p.PrivateNetwork, supportedNetworks(p.Provider))
	}

	return tpl, nil
}

func supportedNetworks(p models.CloudProvider) string {
	switch p {
	case models.CloudAWS:
		return "privatelink or tunnel"
	case models.CloudGCP:
		return "psc or tunnel"
	}

	return "tunnel"
}

// GenerateAccessPolicy disables every customer login path. Operators reach the instance through
// the provider's console session (SSM, IAP, Hetzner rescue), never through injected keys.
func GenerateAccessPolicy(p models.CloudProfileConfig) (AccessPolicy, error) {
	if !p.NoCustomerSSH {
		return AccessPolicy{}, ErrCustomerSSH
	}

	policy := AccessPolicy{SSHAuthorizedKeys: []string{}, Metadata: map[string]string{},
		CloudInit: strings.Join([]string{
			"#cloud-config",
			"ssh_pwauth: false",
			"disable_root: true",
			"ssh_deletekeys: true",
			"ssh_authorized_keys: []",
			"runcmd:",
			"  - [systemctl, disable, --now, ssh.socket, ssh.service]",
		}, "\n")}

	switch p.Provider {
	case models.CloudAWS:
		policy.Metadata["key_name"] = ""
		policy.Metadata["http_tokens"] = "required"
	case models.CloudGCP:
		policy.Metadata["block-project-ssh-keys"] = "true"
		policy.Metadata["enable-oslogin"] = "true"
	case models.CloudHetzner:
		policy.Metadata["ssh_keys"] = ""
	default:
		return AccessPolicy{}, fmt.Errorf("unknown provider %q", p.Provider)
	}

	return policy, nil
}

// AssertNoCustomerSSH fails when a policy carries any key or allows password login.
func AssertNoCustomerSSH(a AccessPolicy) error {
	if len(a.SSHAuthorizedKeys) > 0 || a.PasswordAuth {
		return ErrCustomerSSH
	}

	if v := a.Metadata["ssh-keys"]; v != "" {
		return ErrCustomerSSH
	}

	if v := a.Metadata["ssh_keys"]; v != "" {
		return ErrCustomerSSH
	}

	if v := a.Metadata["key_name"]; v != "" {
		return ErrCustomerSSH
	}

	return nil
}

// DeploymentPlan is everything generated for one cloud profile.
type DeploymentPlan struct {
	Profile        models.CloudProfileConfig `json:"profile"`
	Instance       InstanceType              `json:"instance"`
	DockerPlatform string                    `json:"dockerPlatform"`
	Pool           *PoolPlan                 `json:"pool,omitempty"`
	Reseed         *ReseedPlan               `json:"reseed,omitempty"`
	Network        NetworkTemplate           `json:"network"`
	Access         AccessPolicy              `json:"access"`
}

// nvmeDevices names the ephemeral local devices by stable path.
func nvmeDevices(it InstanceType) []string {
	if it.Provider == models.CloudGCP {
		return []string{"/dev/disk/by-id/google-local-nvme-ssd-0", "/dev/disk/by-id/google-local-nvme-ssd-1"}
	}

	return []string{"/dev/disk/by-id/dblab-local-nvme-0", "/dev/disk/by-id/dblab-local-nvme-1"}
}

// PlanDeployment validates the profile and generates the instance, pool, network and access plans.
func PlanDeployment(p models.CloudProfileConfig) (DeploymentPlan, error) {
	plan := DeploymentPlan{Profile: p}

	if p.Arch != models.ArchAMD64 && p.Arch != models.ArchARM64 {
		return plan, fmt.Errorf("unknown arch %q, expected amd64 or arm64", p.Arch)
	}

	access, err := GenerateAccessPolicy(p)
	if err != nil {
		return plan, err
	}

	instance, err := SelectInstance(p)
	if err != nil {
		return plan, err
	}

	network, err := GenerateNetworkTemplate(p)
	if err != nil {
		return plan, err
	}

	plan.Instance, plan.Network, plan.Access, plan.DockerPlatform = instance, network, access, DockerPlatform(p.Arch)

	if err := planStorage(&plan, p, instance); err != nil {
		return plan, err
	}

	return plan, nil
}

func planStorage(plan *DeploymentPlan, p models.CloudProfileConfig, instance InstanceType) error {
	switch p.NVMeMode {
	case models.NVMeReseed:
		reseed, err := GenerateReseedPlan(p, nvmeDevices(instance))
		if err != nil {
			return err
		}

		plan.Reseed = &reseed

		return nil
	case models.NVMeL2ARCSLOG:
		durable, err := durablePool(p)
		if err != nil {
			return err
		}

		pool, err := GenerateL2ARCSLOGPlan(durable, nvmeDevices(instance))
		if err != nil {
			return err
		}

		plan.Pool = &pool

		return nil
	case models.NVMeNone, "":
		if p.MultiDiskVdevs.TargetTiB <= 0 {
			return nil
		}

		pool, err := durablePool(p)
		if err != nil {
			return err
		}

		plan.Pool = &pool

		return nil
	}

	return fmt.Errorf("unknown nvme mode %q", p.NVMeMode)
}

func durablePool(p models.CloudProfileConfig) (PoolPlan, error) {
	if p.MultiDiskVdevs.TargetTiB <= 0 {
		p.MultiDiskVdevs.TargetTiB = p.DataSizeTiB
	}

	return GenerateMultiDiskPlan(p, devicePrefix[p.Provider])
}
