/*
2026 © Postgres.ai
*/

package parity

import (
	"context"
	"fmt"
	"math"
	"strings"
	"unicode"
)

const (
	giB = int64(1024 * 1024 * 1024)

	// physicalModeThresholdBytes is the database size (100 GiB) above which
	// physical retrieval is strongly preferred over logical dump/restore.
	physicalModeThresholdBytes = 100 * giB

	modePhysical = "physical"
	modeLogical  = "logical"

	storageUSDPerGBMonth    = 0.12
	minStorageGB            = 50.0
	logicalHeadroomFactor   = 2.0
	physicalHeadroomFactor  = 1.5
	smallTierMaxGB          = 50.0
	mediumTierMaxGB         = 250.0
	largeTierMaxGB          = 1000.0
	smallComputeMonthlyUSD  = 60.00
	mediumComputeMonthlyUSD = 140.00
	largeComputeMonthlyUSD  = 280.00
	xlargeComputeMonthlyUSD = 560.00
	usdRoundingFactor       = 100.0
	defaultIdentTokenCap    = 4
	confidenceHigh          = riskHigh
	confidenceMedium        = "medium"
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
	PGVersion              string             `json:"pg_version"`
	ServerVersionNum       int                `json:"server_version_num,omitempty"`
	GlibcVersion           string             `json:"glibc_version,omitempty"`
	CollationProvider      string             `json:"collation_provider,omitempty"`
	CollationVersion       string             `json:"collation_version,omitempty"`
	TargetCollationVersion string             `json:"target_collation_version,omitempty"`
	SourceLocale           string             `json:"source_locale,omitempty"`
	Extensions             []string           `json:"extensions,omitempty"`
	DatabaseSizeBytes      int64              `json:"database_size_bytes,omitempty"`
	Columns                []ColumnMeta       `json:"columns,omitempty"`
	Provider               string             `json:"provider,omitempty"`
	Arch                   string             `json:"arch,omitempty"`
	TargetImage            string             `json:"target_image,omitempty"`
	TargetGlibc            string             `json:"target_glibc,omitempty"`
	MinorPolicy            MinorVersionPolicy `json:"minor_policy,omitempty"`
	PinnedDigest           string             `json:"pinned_digest,omitempty"`
}

// EnrichedProbeResult is the enriched backend payload derived from source metadata.
type EnrichedProbeResult struct {
	PIIHints              []PIIHint             `json:"pii_hints"`
	RecommendedMode       string                `json:"recommended_mode"` // "physical" or "logical"
	RecommendedModeReason string                `json:"recommended_mode_reason"`
	EstimatedMonthlyUSD   float64               `json:"estimated_monthly_usd"`
	CostBreakdown         CostEstimate          `json:"cost_breakdown"`
	RecommendedImage      string                `json:"recommended_image"`
	CustomBuildArgs       *CustomBuildArgs      `json:"custom_build_args,omitempty"`
	ParityWarnings        []string              `json:"parity_warnings"`
	PG19ExtensionReport   *PG19ExtensionReport  `json:"pg19_extension_report,omitempty"`
	ParsedVersion         PGVersion             `json:"parsed_version"`
	GlibcEntry            *GlibcEntry           `json:"glibc_entry,omitempty"`
	MinorCheck            *MinorCheckResult     `json:"minor_check,omitempty"`
	CollationCheck        *CollationCheckResult `json:"collation_check,omitempty"`
}

// EnrichProbe analyzes source database metadata using the embedded offline image
// catalog and produces PII hints, retrieval mode & monthly cost estimates,
// recommended container image, optional custom build args, parity warnings, and
// (for PG19+) an extension readiness report.
func EnrichProbe(in SourceProbeInput) EnrichedProbeResult {
	return EnrichProbeWithResolver(context.Background(), in, nil)
}

// EnrichProbeWithResolver analyzes source database metadata using resolver for live
// registry image resolution (falling back to the embedded snapshot when resolver is nil).
func EnrichProbeWithResolver(ctx context.Context, in SourceProbeInput, resolver ImageResolver) EnrichedProbeResult {
	res := EnrichedProbeResult{
		PIIHints:       detectPIIHints(in.Columns),
		ParityWarnings: []string{},
	}

	// 1. parse source postgresql version.
	ver, err := resolveSourceVersion(in.PGVersion, in.ServerVersionNum)
	if err != nil {
		res.ParityWarnings = append(res.ParityWarnings,
			fmt.Sprintf("Could not parse source PostgreSQL version (%v); falling back to generic recommendations.", err))
	} else {
		res.ParsedVersion = ver
	}

	// 2. retrieval mode recommendation (physical vs logical).
	res.RecommendedMode, res.RecommendedModeReason = recommendRetrievalMode(in.DatabaseSizeBytes, in.Provider)
	if res.RecommendedMode == modeLogical && in.DatabaseSizeBytes >= physicalModeThresholdBytes {
		res.ParityWarnings = append(res.ParityWarnings,
			fmt.Sprintf("Database size is %.1f GiB on managed provider %q; logical dump/restore may be slow — "+
				"consider cloud snapshot cloning or parallel dump tuning.",
				float64(in.DatabaseSizeBytes)/float64(giB), in.Provider))
	}

	// 3. monthly cost estimate.
	res.CostBreakdown = estimateMonthlyCost(in.DatabaseSizeBytes, res.RecommendedMode)
	res.EstimatedMonthlyUSD = res.CostBreakdown.TotalMonthlyUSD

	// 4. collation & glibc parity + pullable image resolution.
	collProvider := normalizeCollationProvider(in.CollationProvider)
	providerKey := resolveProviderKey(in.Provider, in.TargetImage)
	sourceColl := resolveSourceCollationVersion(collProvider, in.CollationVersion, in.GlibcVersion)

	collCheck := CheckCollationParityWithContext(ctx, CollationCheckInput{
		SourceProvider:       in.CollationProvider,
		SourceLocale:         in.SourceLocale,
		SourceDatCollVersion: sourceColl,
		TargetDatCollVersion: in.TargetCollationVersion,
		TargetGlibcVersion:   in.TargetGlibc,
		SourceVersion:        ver,
		Provider:             providerKey,
		Arch:                 in.Arch,
		PinnedDigest:         in.PinnedDigest,
		Resolver:             resolver,
	})
	res.CollationCheck = &collCheck
	res.GlibcEntry = collCheck.RecommendedEntry

	glibcForImage := resolveGlibcForImage(collProvider, in.SourceLocale, &collCheck, sourceColl)
	requireMinor := !ver.IsZero() && (ver.Minor > 0 || ver.PreRelease != "")

	switch {
	case !ver.IsZero():
		res.RecommendedImage, res.CustomBuildArgs = ResolveImagePlan(
			ctx, resolver, providerKey, "", ver, glibcForImage, in.Arch, in.PinnedDigest, requireMinor,
		)
	case collCheck.RecommendedImage != "":
		res.RecommendedImage = collCheck.RecommendedImage
		res.CustomBuildArgs = collCheck.CustomBuildArgs
	}

	switch {
	case !collCheck.Match && collCheck.MismatchReason != "":
		res.ParityWarnings = append(res.ParityWarnings, collCheck.MismatchReason)
	case collCheck.RiskLevel == riskLow && collCheck.Remediation != "":
		res.ParityWarnings = append(res.ParityWarnings, collCheck.Remediation)
	}

	// 5. minor version check if target image was supplied.
	if in.TargetImage != "" && !ver.IsZero() {
		if targetVer, ok := ParseMinorFromImage(in.TargetImage); ok {
			minorRes := CheckMinorVersionWithResolver(
				ctx, resolver, providerKey, ver, targetVer, in.MinorPolicy, in.TargetImage, glibcForImage, in.Arch, in.PinnedDigest,
			)
			res.MinorCheck = &minorRes

			for _, d := range minorRes.Diagnostics {
				if d.Severity == severityError || d.Severity == severityWarning {
					res.ParityWarnings = append(res.ParityWarnings, d.Summary)
				}
			}
		}
	}

	// 6. pg19 pre-release & extension readiness.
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

	// 7. pii masking reminder.
	if len(res.PIIHints) > 0 {
		res.ParityWarnings = append(res.ParityWarnings,
			fmt.Sprintf("Detected %d potential PII column(s); configure masking/anonymization before sharing clones.", len(res.PIIHints)))
	}

	return res
}

func resolveSourceCollationVersion(collProvider, collationVersion, glibcVersion string) string {
	// icu and builtin providers never inherit glibc_version as their collation version.
	if collProvider == providerICU || collProvider == providerBuiltin {
		return strings.TrimSpace(collationVersion)
	}

	return firstNonEmpty(collationVersion, glibcVersion)
}

func resolveGlibcForImage(
	collProvider string,
	sourceLocale string,
	collCheck *CollationCheckResult,
	sourceColl string,
) string {
	if collProvider == providerICU || collProvider == providerBuiltin || isImmuneLocale(strings.ToUpper(strings.TrimSpace(sourceLocale))) {
		return ""
	}

	if collCheck != nil && collCheck.RecommendedEntry != nil {
		return collCheck.RecommendedEntry.GlibcVersion
	}

	return NormalizeGlibcVersion(sourceColl)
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
		return modeLogical, fmt.Sprintf(
			"Managed provider %q restricts physical WAL/basebackup access; logical dump/restore is recommended.", prov,
		)
	}

	if sizeBytes >= physicalModeThresholdBytes {
		return modePhysical, fmt.Sprintf(
			"Database size (%.1f GiB) is at or above 100 GiB; physical mode (WAL-G / pgBackRest) provides faster refresh and continuous sync.",
			float64(sizeBytes)/float64(giB),
		)
	}

	return modeLogical, "Database is under 100 GiB; logical mode offers the simplest setup with low operational overhead."
}

func estimateMonthlyCost(sizeBytes int64, mode string) CostEstimate {
	sizeGB := float64(sizeBytes) / float64(giB)
	if sizeGB < 0 {
		sizeGB = 0
	}

	// logical mode needs 2x pool headroom for double-buffering refreshes; physical uses 1.5x for zfs snapshots + wal.
	multiplier := logicalHeadroomFactor
	if mode == modePhysical {
		multiplier = physicalHeadroomFactor
	}

	provisionedGB := math.Max(minStorageGB, math.Ceil(sizeGB*multiplier))
	storageUSD := roundUSD(provisionedGB * storageUSDPerGBMonth)

	var (
		tier       string
		computeUSD float64
	)

	switch {
	case sizeGB < smallTierMaxGB:
		tier = "small (2 vCPU, 8 GiB RAM)"
		computeUSD = smallComputeMonthlyUSD
	case sizeGB < mediumTierMaxGB:
		tier = "medium (4 vCPU, 16 GiB RAM)"
		computeUSD = mediumComputeMonthlyUSD
	case sizeGB < largeTierMaxGB:
		tier = "large (8 vCPU, 32 GiB RAM)"
		computeUSD = largeComputeMonthlyUSD
	default:
		tier = "xlarge (16 vCPU, 64 GiB RAM)"
		computeUSD = xlargeComputeMonthlyUSD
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
	return math.Round(v*usdRoundingFactor) / usdRoundingFactor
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
		confidence: confidenceHigh,
		tokens:     []string{"email", "e_mail", "mail_addr"},
		reason:     "Column name indicates an email address.",
	},
	{
		category:   "ssn",
		confidence: confidenceHigh,
		tokens:     []string{"ssn", "social_security", "tax_id", "tin", "national_id", "passport"},
		reason:     "Column name indicates a government-issued identifier.",
	},
	{
		category:   "credit_card",
		confidence: confidenceHigh,
		tokens:     []string{"credit_card", "card_number", "card_num", "cvv", "cvc", "iban", "bank_account", "routing_number"},
		reason:     "Column name indicates payment or banking credentials.",
	},
	{
		category:   "secret",
		confidence: confidenceHigh,
		tokens:     []string{"password", "passwd", "pwd_hash", "secret", "api_key", "access_token", "refresh_token", "private_key"},
		reason:     "Column name indicates authentication secrets or tokens.",
	},
	{
		category:   "phone",
		confidence: confidenceHigh,
		tokens:     []string{"phone", "mobile", "telephone", "msisdn", "cell_number"},
		reason:     "Column name indicates a phone number.",
	},
	{
		category:   "dob",
		confidence: confidenceHigh,
		tokens:     []string{"dob", "date_of_birth", "birth_date", "birthdate"},
		reason:     "Column name indicates a date of birth.",
	},
	{
		category:   "name",
		confidence: confidenceMedium,
		tokens:     []string{"first_name", "last_name", "full_name", "surname", "given_name", "middle_name"},
		reason:     "Column name indicates a personal name.",
	},
	{
		category:   "address",
		confidence: confidenceMedium,
		tokens:     []string{"street_address", "home_address", "billing_address", "shipping_address", "postal_code", "zip_code", "address_line"},
		reason:     "Column name indicates a physical street or postal address.",
	},
	{
		category:   "ip_address",
		confidence: confidenceMedium,
		tokens:     []string{"ip_address", "ip_addr", "client_ip", "remote_ip", "ipv4", "ipv6"},
		reason:     "Column name or type indicates a network IP address.",
	},
}

func detectPIIHints(columns []ColumnMeta) []PIIHint {
	hints := []PIIHint{}

	for _, col := range columns {
		trimmedCol := strings.TrimSpace(col.Column)
		typeLower := strings.ToLower(strings.TrimSpace(col.DataType))

		if trimmedCol == "" {
			continue
		}

		colTokens := tokenizeIdentifier(trimmedCol)
		matched := false

		for _, rule := range piiRules {
			if matchesAnyToken(colTokens, rule.tokens) {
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

		// also flag postgresql inet/cidr columns as ip-address pii when not already matched.
		if !matched && (typeLower == "inet" || typeLower == "cidr") {
			hints = append(hints, PIIHint{
				Schema:     col.Schema,
				Table:      col.Table,
				Column:     col.Column,
				DataType:   col.DataType,
				Category:   "ip_address",
				Confidence: confidenceMedium,
				Reason:     fmt.Sprintf("Column uses PostgreSQL %s type, which commonly stores client IP addresses.", typeLower),
			})
		}
	}

	return hints
}

// tokenizeIdentifier splits a column name on non-alphanumeric separators and
// camelCase boundaries so short PII tokens like "tin" or "dob" match only whole
// identifier words (e.g. "tin", "user_tin", "userTin") and never substrings
// like "rating" or "settings".
func tokenizeIdentifier(name string) []string {
	runes := []rune(name)
	tokens := make([]string, 0, defaultIdentTokenCap)

	var cur strings.Builder

	flush := func() {
		if cur.Len() > 0 {
			tokens = append(tokens, strings.ToLower(cur.String()))
			cur.Reset()
		}
	}

	for i, r := range runes {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			flush()
			continue
		}

		if i > 0 && unicode.IsUpper(r) && unicode.IsLower(runes[i-1]) {
			flush()
		}

		cur.WriteRune(r)
	}

	flush()

	return tokens
}

func matchesAnyToken(colTokens []string, ruleTokens []string) bool {
	if len(colTokens) == 0 {
		return false
	}

	for _, tok := range ruleTokens {
		parts := strings.Split(tok, "_")
		if containsTokenSequence(colTokens, parts) {
			return true
		}
	}

	return false
}

func containsTokenSequence(haystack, needle []string) bool {
	if len(needle) == 0 || len(needle) > len(haystack) {
		return false
	}

	for start := 0; start <= len(haystack)-len(needle); start++ {
		matched := true

		for j := range needle {
			if haystack[start+j] != needle[j] {
				matched = false
				break
			}
		}

		if matched {
			return true
		}
	}

	return false
}
