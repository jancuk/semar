package mcpinstall

import "path/filepath"

const semarRulesBody = `# Semar Testing Rules

Use Semar's MCP tools for deterministic verification rather than guessing or eyeballing results:

1. **Always run tests for verdicts**: Call ` + "`semar_run`" + ` to execute scenarios or suites and check the returned ` + "`passed`" + ` verdict. Never claim a test passed by inspecting code or screenshots alone.
2. **Check readiness when blocked**: If a run fails to start or a tool reports missing prerequisites (config, Chrome, ADB, secrets), call ` + "`semar_doctor`" + ` first and follow its fix hints.
3. **Repair broken UI locators systematically**: When a web or mobile step misses an element after a UI change, call ` + "`semar_repair_locator`" + ` to inspect candidates and apply the verified replacement instead of editing selectors blindly.
4. **Verify use-case coverage before finishing**: Call ` + "`semar_status`" + ` to confirm all use cases for the change are verified (` + "`ship: true`" + `).
5. **Never commit or pass raw secrets**: Never hardcode tokens, passwords, or API keys in ` + "`.semar/semar.yaml`" + `, scenarios, or tool arguments. Reference secrets strictly by environment variable name (e.g. ` + "`env:API_TOKEN`" + `).
`

// RulePlan describes a standalone Semar-owned IDE rule file to write when --rules is enabled.
type RulePlan struct {
	ClientID string
	RelPath  string
	FullPath string
	Content  string
	Note     string
}

// RuleFileForClient returns the standalone Semar-owned rule file path and content for clientID.
// It never targets user-owned files such as CLAUDE.md or AGENTS.md.
func RuleFileForClient(clientID, repoDir string) RulePlan {
	if repoDir == "" {
		repoDir = "."
	}
	switch clientID {
	case "cursor":
		rel := ".cursor/rules/semar.mdc"
		content := "---\ndescription: Semar deterministic testing workflow rules\nalwaysApply: true\n---\n\n" + semarRulesBody
		return RulePlan{
			ClientID: clientID,
			RelPath:  rel,
			FullPath: filepath.Join(repoDir, filepath.FromSlash(rel)),
			Content:  content,
		}
	case "claude":
		rel := ".claude/rules/semar.md"
		return RulePlan{
			ClientID: clientID,
			RelPath:  rel,
			FullPath: filepath.Join(repoDir, filepath.FromSlash(rel)),
			Content:  semarRulesBody,
		}
	case "vscode":
		rel := ".github/instructions/semar.instructions.md"
		content := "---\napplyTo: \"**\"\n---\n\n" + semarRulesBody
		return RulePlan{
			ClientID: clientID,
			RelPath:  rel,
			FullPath: filepath.Join(repoDir, filepath.FromSlash(rel)),
			Content:  content,
		}
	default:
		rel := ".semar/agent-rules.md"
		return RulePlan{
			ClientID: clientID,
			RelPath:  rel,
			FullPath: filepath.Join(repoDir, filepath.FromSlash(rel)),
			Content:  semarRulesBody,
			Note:     "wrote standalone .semar/agent-rules.md (existing CLAUDE.md/AGENTS.md untouched)",
		}
	}
}
