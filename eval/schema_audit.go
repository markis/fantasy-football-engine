package eval

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"
)

const (
	minToolDescriptionRunes   = 25
	categorySchema            = "schema"
	checkIDConstrainedEnums   = "schema.constrained_enums"
	checkNameConstrainedEnums = "Constrained string fields declare enums or valid values"
	checkIDOverlapping        = "schema.overlapping_and_unconfigured"
	checkNameOverlapping      = "No unconfigured or ambiguous overlapping tools advertised"
)

// constrainedStringParams lists string (or string-array) parameter names across
// the MCP surface that accept a closed or semi-closed set of domain values and
// should declare an enum or explicitly document valid options on the parameter.
var constrainedStringParams = map[string]string{
	"source":        "ranking source identifier (e.g. FantasyCalc, Dynasty Daddy, KeepTradeCut, FantasyPros ECR)",
	"position":      "NFL position code (QB, RB, WR, TE, K, DEF)",
	"positions":     "array of NFL position codes (QB, RB, WR, TE, K, DEF)",
	"trend_type":    "Sleeper trend direction (add, drop)",
	paramSeasonType: "NFL season phase (pre, regular, post)",
	"status":        "transaction status filter (complete, pending, failed)",
	schemaKeyType:   "transaction type filter (trade, free_agent, waiver)",
	"sport":         "sport code (nfl)",
	"category":      "Sleeper stat category (stat, proj)",
}

// AuditToolSchemas runs deterministic schema and description checks over the
// advertised tools, plus an optional live probe for unconfigured token-gated tools.
func AuditToolSchemas(ctx context.Context, client *Client, tools []ToolDef) []CheckResult {
	return []CheckResult{
		checkToolDescriptions(tools),
		checkParamDescriptions(tools),
		checkConstrainedStringEnums(tools),
		checkOverlappingTools(ctx, client, tools),
	}
}

func checkToolDescriptions(tools []ToolDef) CheckResult {
	var failures []string
	for _, t := range tools {
		desc := strings.TrimSpace(t.Description)
		runeCount := utf8.RuneCountInString(desc)
		if runeCount <= minToolDescriptionRunes {
			failures = append(failures, fmt.Sprintf("%s: description has %d chars (want >%d): %q",
				t.Name, runeCount, minToolDescriptionRunes, desc))
		}
		schemaType := asString(t.InputSchema[schemaKeyType])
		if schemaType != schemaTypeObject {
			failures = append(failures, fmt.Sprintf("%s: inputSchema.type=%q (want %q)",
				t.Name, schemaType, schemaTypeObject))
		}
	}
	if len(failures) > 0 {
		return CheckResult{
			ID:       "schema.tool_descriptions",
			Category: categorySchema,
			Name:     "Tool descriptions (>25 chars) and object schemas",
			Status:   StatusFail,
			Message:  fmt.Sprintf("%d of %d tools failed description or schema checks", len(failures), len(tools)),
			Details:  failures,
		}
	}
	return CheckResult{
		ID:       "schema.tool_descriptions",
		Category: categorySchema,
		Name:     "Tool descriptions (>25 chars) and object schemas",
		Status:   StatusPass,
		Message:  fmt.Sprintf("All %d tools have descriptions >%d chars and object input schemas", len(tools), minToolDescriptionRunes),
	}
}

func checkParamDescriptions(tools []ToolDef) CheckResult {
	var missing []string
	totalParams := 0
	for _, t := range tools {
		props := asMap(t.InputSchema[schemaKeyProperties])
		if len(props) == 0 {
			continue
		}
		for _, param := range sortedKeys(props) {
			totalParams++
			propMap := asMap(props[param])
			desc := asString(propMap[schemaKeyDesc])
			if strings.TrimSpace(desc) == "" {
				missing = append(missing, fmt.Sprintf("%s.%s", t.Name, param))
			}
		}
	}
	if len(missing) > 0 {
		return CheckResult{
			ID:       "schema.param_descriptions",
			Category: categorySchema,
			Name:     "Every input parameter has a description",
			Status:   StatusFail,
			Message:  fmt.Sprintf("%d of %d input parameters are missing descriptions", len(missing), totalParams),
			Details:  missing,
		}
	}
	return CheckResult{
		ID:       "schema.param_descriptions",
		Category: categorySchema,
		Name:     "Every input parameter has a description",
		Status:   StatusPass,
		Message:  fmt.Sprintf("All %d input parameters across %d tools have descriptions", totalParams, len(tools)),
	}
}

func checkConstrainedStringEnums(tools []ToolDef) CheckResult {
	var undocumented []string
	var proseOnly []string

	for _, t := range tools {
		props := asMap(t.InputSchema[schemaKeyProperties])
		for _, param := range sortedKeys(props) {
			expectedDomain, isConstrained := constrainedStringParams[param]
			if !isConstrained {
				continue
			}
			propMap := asMap(props[param])
			if hasSchemaEnum(propMap) {
				continue
			}
			desc := asString(propMap[schemaKeyDesc])
			if hasDocumentedValuesInDesc(desc) {
				proseOnly = append(proseOnly, fmt.Sprintf("%s.%s: missing JSON Schema enum (prose hint: %q)", t.Name, param, desc))
			} else {
				undocumented = append(undocumented, fmt.Sprintf("%s.%s: missing enum and valid-value docs (%s)",
					t.Name, param, expectedDomain))
			}
		}
	}

	details := make([]string, 0, len(undocumented)+len(proseOnly))
	details = append(details, undocumented...)
	details = append(details, proseOnly...)

	if len(undocumented) > 0 {
		return CheckResult{
			ID:       checkIDConstrainedEnums,
			Category: categorySchema,
			Name:     checkNameConstrainedEnums,
			Status:   StatusFail,
			Message: fmt.Sprintf("%d constrained params lack both enum and parameter docs (%d more have prose hints without enum)",
				len(undocumented), len(proseOnly)),
			Details: details,
		}
	}
	if len(proseOnly) > 0 {
		return CheckResult{
			ID:       checkIDConstrainedEnums,
			Category: categorySchema,
			Name:     checkNameConstrainedEnums,
			Status:   StatusWarn,
			Message:  fmt.Sprintf("%d constrained params document examples in prose but lack JSON Schema enum", len(proseOnly)),
			Details:  details,
		}
	}
	return CheckResult{
		ID:       checkIDConstrainedEnums,
		Category: categorySchema,
		Name:     checkNameConstrainedEnums,
		Status:   StatusPass,
		Message:  "All constrained string parameters declare JSON Schema enums",
	}
}

func hasSchemaEnum(propMap map[string]any) bool {
	if propMap == nil {
		return false
	}
	if len(asSlice(propMap[schemaKeyEnum])) > 0 {
		return true
	}
	if enumStrs, ok := propMap[schemaKeyEnum].([]string); ok && len(enumStrs) > 0 {
		return true
	}
	if items := asMap(propMap[schemaKeyItems]); items != nil {
		return hasSchemaEnum(items)
	}
	return false
}

func hasDocumentedValuesInDesc(desc string) bool {
	lower := strings.ToLower(strings.TrimSpace(desc))
	if lower == "" {
		return false
	}
	indicators := []string{"e.g.", "one of", "pre, regular", "qb, rb", "complete", "free_agent", "add", "fantasycalc"}
	for _, ind := range indicators {
		if strings.Contains(lower, ind) {
			return true
		}
	}
	return false
}

func checkOverlappingTools(ctx context.Context, client *Client, tools []ToolDef) CheckResult {
	byName := make(map[string]ToolDef, len(tools))
	for _, t := range tools {
		byName[t.Name] = t
	}

	issues := findOverlappingToolIssues(byName, client)
	unconfigured := probeUnconfiguredTokenTools(ctx, client, byName)

	allDetails := make([]string, 0, len(unconfigured)+len(issues))
	allDetails = append(allDetails, unconfigured...)
	allDetails = append(allDetails, issues...)

	if len(unconfigured) > 0 {
		return CheckResult{
			ID:       checkIDOverlapping,
			Category: categorySchema,
			Name:     checkNameOverlapping,
			Status:   StatusFail,
			Tool:     toolSleeperMyLeagues,
			Message:  fmt.Sprintf("%d unconfigured token-gated tool group(s) and %d overlap/exposure issue(s)", len(unconfigured), len(issues)),
			Details:  allDetails,
		}
	}
	if len(issues) > 0 {
		return CheckResult{
			ID:       checkIDOverlapping,
			Category: categorySchema,
			Name:     checkNameOverlapping,
			Status:   StatusWarn,
			Message:  fmt.Sprintf("%d overlapping/exposure tool concern(s) found", len(issues)),
			Details:  allDetails,
		}
	}
	return CheckResult{
		ID:       checkIDOverlapping,
		Category: categorySchema,
		Name:     checkNameOverlapping,
		Status:   StatusPass,
		Message:  "No unconfigured or ambiguous overlapping tools detected",
	}
}

func findOverlappingToolIssues(byName map[string]ToolDef, client *Client) []string {
	var issues []string
	overlapPairs := [][2]string{
		{toolSleeperMyLeagues, toolGetUserLeagues},
		{toolSleeperLeagueTxns, "get_league_transactions"},
	}
	for _, pair := range overlapPairs {
		_, hasA := byName[pair[0]]
		_, hasB := byName[pair[1]]
		if hasA && hasB {
			issues = append(issues, fmt.Sprintf(
				"overlapping tools exposed together: %s (GraphQL token-gated) vs %s (public REST)",
				pair[0], pair[1]))
		}
	}
	if _, hasMutation := byName[toolSleeperCreateTxn]; hasMutation && client != nil {
		if strings.HasPrefix(client.Endpoint(), "https://") {
			issues = append(issues, "destructive tool sleeper_create_transaction is exposed on an HTTPS endpoint (mcpReadOnly is false)")
		}
	}
	return issues
}

func probeUnconfiguredTokenTools(ctx context.Context, client *Client, byName map[string]ToolDef) []string {
	if _, hasMyLeagues := byName[toolSleeperMyLeagues]; !hasMyLeagues || client == nil {
		return nil
	}
	var presentTokenTools []string
	for _, name := range []string{toolSleeperMyLeagues, toolSleeperLeagueTxns, toolSleeperCreateTxn} {
		if _, ok := byName[name]; ok {
			presentTokenTools = append(presentTokenTools, name)
		}
	}
	metrics, err := client.CallTool(ctx, toolSleeperMyLeagues, map[string]any{})
	if err == nil && metrics.IsError && isTokenConfigurationError(metrics.ErrorText) {
		return []string{fmt.Sprintf(
			"sleeper.token is not configured on server, yet %d token-requiring tools are advertised in tools/list: [%s] (probe error: %s)",
			len(presentTokenTools), strings.Join(presentTokenTools, ", "), metrics.ErrorText)}
	}
	return nil
}

func isTokenConfigurationError(errText string) bool {
	lower := strings.ToLower(errText)
	return strings.Contains(lower, "token") ||
		strings.Contains(lower, "not configured") ||
		strings.Contains(lower, "unauthorized")
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
