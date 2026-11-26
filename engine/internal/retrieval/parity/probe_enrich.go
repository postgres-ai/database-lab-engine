/*
2026 © Postgres.ai
*/

package parity

import (
	"fmt"
	"math"
	"strings"
)

const (
	giB = int64(1024 * 1024 * 1024)

	// physicalModeThresholdBytes is the database size (100 GiB) above which
	// physical retrieval is strongly preferred over logical dump/restore.
	physicalModeThresholdBytes = 100 * giB
)

// ColumnMeta describes a source table column inspected during source probing.
type ColumnMeta struct {
	Schema   string `json:"schema,omitempty"`
	Table    string `json:"table"`
	Column   string `json:"column"`
	DataType string `json:"data_type,omitempty"`
}

// PIIHint flags a column whose name/type suggests personally identifiable or sensitive data.
type PIIHint struct {
	Schema     string `json:"schema,omitempty"`
	Table      string `json:"table"`
	Column     string `json:"column"`
	DataType   string `json:"data_type,omitempty"`
	Category   string `json:"category"`
	Confidence string `json:"confidence"` // "high", "medium"
	Reason     string `json:"reason"`
}

// CostEstimate breaks down the estimated monthly cloud infrastructure cost for a DBLab host.
type CostEstimate struct {
	StorageGB          float64 `json:"storage_gb"`
	StorageMonthlyUSD  float64 `json:"storage_monthly_usd"`
	ComputeTier        string  `json:"compute_tier"`
	ComputeMonthlyUSD  float64 `json:"compute_monthly_usd"`
	TotalMonthlyUSD    float64 `json:"total_monthly_usd"`
	ThinCloneHeadroomX float64 `json:"thin_clone_headroom_multiplier"`
}

// SourceProbeInput contains source database metadata gathered by the probe step.
type SourceProbeInput struct {
	PGVersion         string             `json:"pg_version"`
	ServerVersionNum  int                `json:"server_version_num,omitempty"`
	GlibcVersion      string             `json:"glibc_version,omitempty"`
	CollationProvider string             `json:"collation_provider,omitempty"`
	CollationVersion  string             `json:"collation_version,omitempty"`
	SourceLocale      string             `json:"source_locale,omitempty"`
	Extensions        []string           `json:"extensions,omitempty"`
	DatabaseSizeBytes int64              `json:"database_size_bytes,omitempty"`
	Columns           []ColumnMeta       `json:"columns,omitempty"`
	Provider          string             `json:"provider,omitempty"`
	Arch              string             `json:"arch,omitempty"`
	TargetImage       string             `json:"target_image,omitempty"`
	TargetGlibc       string             `json:"target_glibc,omitempty"`
	MinorPolicy       MinorVersionPolicy `json:"minor_policy,omitempty"`
	PinnedDigest      string             `json:"pinned_digest,omitempty"`
}

// EnrichedProbeResult is the enriched A1 backend payload derived from source metadata.
type EnrichedProbeResult struct {
	PIIHints              []PIIHint             `json:"pii_hints"`
	RecommendedMode       string                `json:"recommended_mode"` // "physical" or "logical"
	RecommendedModeReason string                `json:"recommended_mode_reason"`
	EstimatedMonthlyUSD   float64               `json:"estimated_monthly_usd"`
	CostBreakdown         CostEstimate          `json:"cost_breakdown"`
	RecommendedImage      string                `json:"recommended_image"`
	ParityWarnings        []string              `json:"parity_warnings"`
	PG19ExtensionReport   *PG19ExtensionReport  `json:"pg19_extension_report,omitempty"`
	ParsedVersion         PGVersion             `json:"parsed_version"`
	GlibcEntry            *GlibcEntry           `json:"glibc_entry,omitempty"`
	MinorCheck            *MinorCheckResult     `json:"minor_check,omitempty"`
	CollationCheck        *CollationCheckResult `json:"collation_check,omitempty"`
}

// EnrichProbe analyzes source database metadata and produces PII hints, retrieval
// mode & monthly cost estimates, recommended container image, parity warnings,
// and (for PG19+) an extension readiness report.
func EnrichProbe(in SourceProbeInput) EnrichedProbeResult {
	res := EnrichedProbeResult{
		PIIHints:       detectPIIHints(in.Columns),
		ParityWarnings: []string{},
	}

	// 1. Parse source PostgreSQL version.
	ver, err := resolveSourceVersion(in.PGVersion, in.ServerVersionNum)
	if err != nil {
		res.ParityWarnings = append(res.ParityWarnings,
			fmt.Sprintf("Could not parse source PostgreSQL version (%v); falling back to generic recommendations.", err))
	} else {
		res.ParsedVersion = ver
	}

	// 2. Retrieval mode recommendation (physical vs logical).
	res.RecommendedMode, res.RecommendedModeReason = recommendRetrievalMode(in.DatabaseSizeBytes, in.Provider)
	if res.RecommendedMode == "logical" && in.DatabaseSizeBytes >= physicalModeThresholdBytes {
		res.ParityWarnings = append(res.ParityWarnings,
			fmt.Sprintf("Database size is %.1f GiB on managed provider %q; logical dump/restore may be slow — consider RDS/cloud snapshot cloning or parallel dump tuning.",
				float64(in.DatabaseSizeBytes)/float64(giB), in.Provider))
	}

	// 3. Monthly cost estimate.
	res.CostBreakdown = estimateMonthlyCost(in.DatabaseSizeBytes, res.RecommendedMode)
	res.EstimatedMonthlyUSD = res.CostBreakdown.TotalMonthlyUSD

	// 4. Collation & glibc parity + image recommendation.
	baseRepo := providerRepoForImage(in.Provider)
	collVersion := firstNonEmpty(in.CollationVersion, in.GlibcVersion)
	collCheck := CheckCollationParity(CollationCheckInput{
		SourceProvider:       in.CollationProvider,
		SourceLocale:         in.SourceLocale,
		SourceDatCollVersion: collVersion,
		TargetGlibcVersion:   in.TargetGlibc,
		SourceVersion:        ver,
		Arch:                 in.Arch,
		BaseRepo:             baseRepo,
		PinnedDigest:         in.PinnedDigest,
	})
	res.CollationCheck = &collCheck
	res.GlibcEntry = collCheck.RecommendedEntry

	glibcSuffix := ""
	if collCheck.RecommendedEntry != nil {
		glibcSuffix = collCheck.RecommendedEntry.TagSuffix
	} else if norm := NormalizeGlibcVersion(collVersion); norm != "" {
		glibcSuffix = norm
	}

	if !ver.IsZero() {
		res.RecommendedImage = ResolveImageTag(baseRepo, ver, glibcSuffix, in.PinnedDigest)
	} else if collCheck.RecommendedImage != "" {
		res.RecommendedImage = collCheck.RecommendedImage
	}

	if !collCheck.Match && collCheck.MismatchReason != "" {
		res.ParityWarnings = append(res.ParityWarnings, collCheck.MismatchReason)
	} else if collCheck.RiskLevel == "low" && collCheck.Remediation != "" {
		res.ParityWarnings = append(res.ParityWarnings, collCheck.Remediation)
	}

	// 5. Minor version check if target image was supplied.
	if in.TargetImage != "" && !ver.IsZero() {
		if targetVer, ok := ParseMinorFromImage(in.TargetImage); ok {
			minorRes := CheckMinorVersion(ver, targetVer, in.MinorPolicy, baseRepo, glibcSuffix, in.PinnedDigest)
			res.MinorCheck = &minorRes

			for _, d := range minorRes.Diagnostics {
				if d.Severity == "error" || d.Severity == "warning" {
					res.ParityWarnings = append(res.ParityWarnings, d.Summary)
				}
			}
		}
	}

	// 6. PG19 pre-release & extension readiness.
	if ver.IsPG19OrNewer() {
		if ver.IsPreRelease() {
			res.ParityWarnings = append(res.ParityWarnings,
				fmt.Sprintf("Source runs PostgreSQL %s pre-release; catalog/WAL format may change before GA.", ver.String()))
		}

		extReport := CheckPG19Extensions(in.Extensions)
		res.PG19ExtensionReport = &extReport

		if !extReport.ReadyForPG19 {
			res.ParityWarnings = append(res.ParityWarnings, extReport.Summary)
		}
	}

	// 7. PII masking reminder.
	if len(res.PIIHints) > 0 {
		res.ParityWarnings = append(res.ParityWarnings,
			fmt.Sprintf("Detected %d potential PII column(s); configure masking/anonymization before sharing clones.", len(res.PIIHints)))
	}

	return res
}

func resolveSourceVersion(raw string, versionNum int) (PGVersion, error) {
	if strings.TrimSpace(raw) != "" {
		v, err := ParsePGVersion(raw)
		if err == nil {
			return v, nil
		}

		if versionNum > 0 {
			return ParseServerVersionNum(versionNum)
		}

		return PGVersion{}, err
	}

	if versionNum > 0 {
		return ParseServerVersionNum(versionNum)
	}

	return PGVersion{}, fmt.Errorf("no version supplied")
}

// managedLogicalProviders are cloud-managed Postgres services without direct
// physical data-directory/WAL archive access by default.
var managedLogicalProviders = map[string]bool{
	"rds":       true,
	"aurora":    true,
	"supabase":  true,
	"cloudsql":  true,
	"heroku":    true,
	"azure":     true,
	"neon":      true,
	"timescale": true,
}

func recommendRetrievalMode(sizeBytes int64, provider string) (string, string) {
	prov := strings.ToLower(strings.TrimSpace(provider))

	if managedLogicalProviders[prov] {
		return "logical", fmt.Sprintf("Managed provider %q restricts physical WAL/basebackup access; logical dump/restore is recommended.", prov)
	}

	if sizeBytes >= physicalModeThresholdBytes {
		return "physical", fmt.Sprintf("Database size (%.1f GiB) is at or above 100 GiB; physical mode (WAL-G / pgBackRest) provides faster refresh and continuous sync.",
			float64(sizeBytes)/float64(giB))
	}

	return "logical", "Database is under 100 GiB; logical mode offers the simplest setup with low operational overhead."
}

func estimateMonthlyCost(sizeBytes int64, mode string) CostEstimate {
	const (
		storageUSDPerGBMonth = 0.12 // gp3 / pd-ssd equivalent
		minStorageGB         = 50.0
	)

	sizeGB := float64(sizeBytes) / float64(giB)
	if sizeGB < 0 {
		sizeGB = 0
	}

	// Logical mode needs 2x pool headroom for double-buffering refreshes; physical uses 1.5x for ZFS snapshots + WAL.
	multiplier := 2.0
	if mode == "physical" {
		multiplier = 1.5
	}

	provisionedGB := math.Max(minStorageGB, math.Ceil(sizeGB*multiplier))
	storageUSD := roundUSD(provisionedGB * storageUSDPerGBMonth)

	var (
		tier       string
		computeUSD float64
	)

	switch {
	case sizeGB < 50:
		tier = "small (2 vCPU, 8 GiB RAM)"
		computeUSD = 60.00
	case sizeGB < 250:
		tier = "medium (4 vCPU, 16 GiB RAM)"
		computeUSD = 140.00
	case sizeGB < 1000:
		tier = "large (8 vCPU, 32 GiB RAM)"
		computeUSD = 280.00
	default:
		tier = "xlarge (16 vCPU, 64 GiB RAM)"
		computeUSD = 560.00
	}

	return CostEstimate{
		StorageGB:          provisionedGB,
		StorageMonthlyUSD:  storageUSD,
		ComputeTier:        tier,
		ComputeMonthlyUSD:  computeUSD,
		TotalMonthlyUSD:    roundUSD(storageUSD + computeUSD),
		ThinCloneHeadroomX: multiplier,
	}
}

func roundUSD(v float64) float64 {
	return math.Round(v*100) / 100
}

func providerRepoForImage(provider string) string {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "", "generic", "azure", "self-managed":
		return defaultExtendedRepo
	case "cloudsql":
		return "registry.gitlab.com/postgres-ai/se-images/google-cloud-sql"
	case "timescale":
		return "registry.gitlab.com/postgres-ai/se-images/timescale-cloud"
	default:
		return "registry.gitlab.com/postgres-ai/se-images/" + strings.ToLower(strings.TrimSpace(provider))
	}
}

type piiRule struct {
	category   string
	confidence string
	tokens     []string
	reason     string
}

var piiRules = []piiRule{
	{
		category:   "email",
		confidence: "high",
		tokens:     []string{"email", "e_mail", "mail_addr"},
		reason:     "Column name indicates an email address.",
	},
	{
		category:   "ssn",
		confidence: "high",
		tokens:     []string{"ssn", "social_security", "tax_id", "tin", "national_id", "passport"},
		reason:     "Column name indicates a government-issued identifier.",
	},
	{
		category:   "credit_card",
		confidence: "high",
		tokens:     []string{"credit_card", "card_number", "card_num", "cvv", "cvc", "iban", "bank_account", "routing_number"},
		reason:     "Column name indicates payment or banking credentials.",
	},
	{
		category:   "secret",
		confidence: "high",
		tokens:     []string{"password", "passwd", "pwd_hash", "secret", "api_key", "access_token", "refresh_token", "private_key"},
		reason:     "Column name indicates authentication secrets or tokens.",
	},
	{
		category:   "phone",
		confidence: "high",
		tokens:     []string{"phone", "mobile", "telephone", "msisdn", "cell_number"},
		reason:     "Column name indicates a phone number.",
	},
	{
		category:   "dob",
		confidence: "high",
		tokens:     []string{"dob", "date_of_birth", "birth_date", "birthdate"},
		reason:     "Column name indicates a date of birth.",
	},
	{
		category:   "name",
		confidence: "medium",
		tokens:     []string{"first_name", "last_name", "full_name", "surname", "given_name", "middle_name"},
		reason:     "Column name indicates a personal name.",
	},
	{
		category:   "address",
		confidence: "medium",
		tokens:     []string{"street_address", "home_address", "billing_address", "shipping_address", "postal_code", "zip_code", "address_line"},
		reason:     "Column name indicates a physical street or postal address.",
	},
	{
		category:   "ip_address",
		confidence: "medium",
		tokens:     []string{"ip_address", "ip_addr", "client_ip", "remote_ip", "ipv4", "ipv6"},
		reason:     "Column name or type indicates a network IP address.",
	},
}

func detectPIIHints(columns []ColumnMeta) []PIIHint {
	hints := []PIIHint{}

	for _, col := range columns {
		colLower := strings.ToLower(strings.TrimSpace(col.Column))
		typeLower := strings.ToLower(strings.TrimSpace(col.DataType))

		if colLower == "" {
			continue
		}

		matched := false

		for _, rule := range piiRules {
			if matchesAnyToken(colLower, rule.tokens) {
				hints = append(hints, PIIHint{
					Schema:     col.Schema,
					Table:      col.Table,
					Column:     col.Column,
					DataType:   col.DataType,
					Category:   rule.category,
					Confidence: rule.confidence,
					Reason:     rule.reason,
				})
				matched = true

				break
			}
		}

		// Also flag PostgreSQL inet/cidr columns as IP-address PII when not already matched.
		if !matched && (typeLower == "inet" || typeLower == "cidr") {
			hints = append(hints, PIIHint{
				Schema:     col.Schema,
				Table:      col.Table,
				Column:     col.Column,
				DataType:   col.DataType,
				Category:   "ip_address",
				Confidence: "medium",
				Reason:     fmt.Sprintf("Column uses PostgreSQL %s type, which commonly stores client IP addresses.", typeLower),
			})
		}
	}

	return hints
}

func matchesAnyToken(colLower string, tokens []string) bool {
	for _, tok := range tokens {
		if colLower == tok || strings.Contains(colLower, tok) {
			return true
		}
	}

	return false
}
