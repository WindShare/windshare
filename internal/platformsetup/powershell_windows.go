package platformsetup

import (
	_ "embed"
	"encoding/base64"
	"encoding/binary"
	"strings"
	"unicode/utf16"
)

//go:embed windows/inbound.ps1
var inboundScript string

//go:embed windows/inspect.ps1
var inspectPolicyScript string

var inspectScript = inboundScript + "\n" + inspectPolicyScript

//go:embed windows/rules.ps1
var rulesScript string

//go:embed windows/elevate.ps1
var elevateScript string

func quotePowerShell(value string) string { return "'" + strings.ReplaceAll(value, "'", "''") + "'" }

func encodePowerShell(script string) string {
	units := utf16.Encode([]rune(script))
	buffer := make([]byte, 2*len(units))
	for index, unit := range units {
		binary.LittleEndian.PutUint16(buffer[index*2:], unit)
	}
	return base64.StdEncoding.EncodeToString(buffer)
}

func elevatedRuleScript(script string) string {
	return "& {\n" + elevateScript + "\n} -RulesScript " + quotePowerShell(script)
}

func ruleScript(executable string, action RuleAction) string {
	var operation string
	script := rulesScript
	switch action {
	case AddMissingRules:
		operation = "add-missing"
		script = inboundScript + "\n" + script
	case RestoreRules:
		operation = "restore"
	case RemoveRules:
		operation = "remove"
	default:
		return ""
	}
	return executableBinding(executable) + "$RuleAction = '" + operation + "'\n" + script
}

// A path can contain typographic quotes that PowerShell parses as delimiters.
// Inspection and mutation must both use the exact same path.
func executableBinding(executable string) string {
	return "$Executable = [Text.Encoding]::Unicode.GetString([Convert]::FromBase64String('" +
		encodePowerShell(executable) + "'))\n"
}
