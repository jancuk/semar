package ciinit

import (
	"fmt"
	"sort"
	"strings"
)

func renderGitHubWorkflow(cfg ResolvedConfig) string {
	var sb strings.Builder
	sb.WriteString("name: Semar Tests\n\n")
	sb.WriteString("on:\n")
	sb.WriteString("  pull_request:\n")
	fmt.Fprintf(&sb, "    branches: [%s]\n", yamlSingleQuote(cfg.Branch))
	sb.WriteString("  push:\n")
	fmt.Fprintf(&sb, "    branches: [%s]\n", yamlSingleQuote(cfg.Branch))
	sb.WriteString("  schedule:\n")
	sb.WriteString("    - cron: '0 6 * * *'\n")
	sb.WriteString("  workflow_dispatch:\n\n")

	sb.WriteString("permissions:\n")
	sb.WriteString("  contents: read\n")
	if cfg.PRComment {
		sb.WriteString("  pull-requests: write\n")
	}
	sb.WriteString("\njobs:\n")
	sb.WriteString("  semar:\n")
	sb.WriteString("    runs-on: ubuntu-latest\n")
	sb.WriteString("    steps:\n")
	sb.WriteString("      - name: Checkout\n")
	sb.WriteString("        uses: actions/checkout@v4\n\n")
	sb.WriteString("      - name: Set up Go\n")
	sb.WriteString("        uses: actions/setup-go@v5\n")
	sb.WriteString("        with:\n")
	fmt.Fprintf(&sb, "          go-version: %s\n\n", yamlSingleQuote(cfg.GoVersion))
	sb.WriteString("      - name: Install Semar\n")
	sb.WriteString("        run: go install github.com/jancuk/semar/cmd/semar@latest\n\n")

	sb.WriteString("      - name: Run Semar\n")
	if len(cfg.SecretEnvNames) > 0 {
		sb.WriteString("        env:\n")
		names := sortedUnique(cfg.SecretEnvNames)
		for _, name := range names {
			fmt.Fprintf(&sb, "          %s: ${{ secrets.%s }}\n", name, name)
		}
	}
	fmt.Fprintf(&sb, "        run: %s\n\n", semarRunCommand(cfg))

	sb.WriteString("      - name: Upload Semar report\n")
	sb.WriteString("        if: always()\n")
	sb.WriteString("        uses: actions/upload-artifact@v4\n")
	sb.WriteString("        with:\n")
	sb.WriteString("          name: semar-report\n")
	sb.WriteString("          path: semar-report/\n")
	sb.WriteString("          if-no-files-found: ignore\n")

	if cfg.PRComment {
		sb.WriteString("\n      - name: Post PR summary comment\n")
		sb.WriteString("        if: always() && github.event_name == 'pull_request'\n")
		sb.WriteString("        continue-on-error: true\n")
		sb.WriteString("        uses: actions/github-script@v7\n")
		sb.WriteString("        with:\n")
		sb.WriteString("          script: |\n")
		sb.WriteString("            const fs = require('fs');\n")
		sb.WriteString("            const path = 'semar-report/summary.md';\n")
		sb.WriteString("            if (!fs.existsSync(path)) return;\n")
		sb.WriteString("            const marker = '<!-- semar-report -->';\n")
		sb.WriteString("            const body = marker + '\\n' + fs.readFileSync(path, 'utf8');\n")
		sb.WriteString("            const { owner, repo } = context.repo;\n")
		sb.WriteString("            const issue_number = context.issue.number;\n")
		sb.WriteString("            const comments = await github.paginate(github.rest.issues.listComments, { owner, repo, issue_number });\n")
		sb.WriteString("            const existing = comments.find(c => c.body && c.body.includes(marker));\n")
		sb.WriteString("            if (existing) {\n")
		sb.WriteString("              await github.rest.issues.updateComment({ owner, repo, comment_id: existing.id, body });\n")
		sb.WriteString("            } else {\n")
		sb.WriteString("              await github.rest.issues.createComment({ owner, repo, issue_number, body });\n")
		sb.WriteString("            }\n")
	}

	return sb.String()
}

func renderGitLabCI(cfg ResolvedConfig) string {
	var sb strings.Builder
	sb.WriteString("stages:\n")
	sb.WriteString("  - test\n\n")

	if len(cfg.SecretEnvNames) > 0 {
		sb.WriteString("# Configure the following masked CI/CD variables in GitLab Settings -> CI/CD -> Variables:\n")
		for _, name := range sortedUnique(cfg.SecretEnvNames) {
			fmt.Fprintf(&sb, "# - %s\n", name)
		}
		sb.WriteString("\n")
	}

	sb.WriteString("semar-test:\n")
	sb.WriteString("  stage: test\n")
	fmt.Fprintf(&sb, "  image: golang:%s\n", cfg.GoVersion)
	sb.WriteString("  rules:\n")
	sb.WriteString("    - if: '$CI_PIPELINE_SOURCE == \"merge_request_event\"'\n")
	fmt.Fprintf(&sb, "    - if: '$CI_COMMIT_BRANCH == %q'\n", cfg.Branch)
	sb.WriteString("    - if: '$CI_PIPELINE_SOURCE == \"schedule\"'\n")
	sb.WriteString("  script:\n")
	sb.WriteString("    - go install github.com/jancuk/semar/cmd/semar@latest\n")
	fmt.Fprintf(&sb, "    - %s\n", semarRunCommand(cfg))
	if cfg.PRComment {
		sb.WriteString("  after_script:\n")
		sb.WriteString("    - |\n")
		sb.WriteString("      if [ -n \"$CI_MERGE_REQUEST_IID\" ] && [ -n \"$GITLAB_TOKEN\" ] && [ -f semar-report/summary.md ]; then\n")
		sb.WriteString("        BODY=\"$(printf '<!-- semar-report -->\\n'; cat semar-report/summary.md)\"\n")
		sb.WriteString("        NOTES_URL=\"$CI_API_V4_URL/projects/$CI_PROJECT_ID/merge_requests/$CI_MERGE_REQUEST_IID/notes\"\n")
		sb.WriteString("        NOTE_ID=\"$(curl --silent --show-error --fail --header \"PRIVATE-TOKEN: $GITLAB_TOKEN\" \"$NOTES_URL?per_page=100\" | tr '{' '\\n' | grep '<!-- semar-report -->' | sed -n 's/.*\"id\":\\([0-9]*\\).*/\\1/p' | head -n 1 || true)\"\n")
		sb.WriteString("        if [ -n \"$NOTE_ID\" ]; then\n")
		sb.WriteString("          curl --silent --show-error --fail --request PUT \\\n")
		sb.WriteString("            --header \"PRIVATE-TOKEN: $GITLAB_TOKEN\" \\\n")
		sb.WriteString("            --data-urlencode \"body=$BODY\" \\\n")
		sb.WriteString("            \"$NOTES_URL/$NOTE_ID\" || true\n")
		sb.WriteString("        else\n")
		sb.WriteString("          curl --silent --show-error --fail --request POST \\\n")
		sb.WriteString("            --header \"PRIVATE-TOKEN: $GITLAB_TOKEN\" \\\n")
		sb.WriteString("            --data-urlencode \"body=$BODY\" \\\n")
		sb.WriteString("            \"$NOTES_URL\" || true\n")
		sb.WriteString("        fi\n")
		sb.WriteString("      fi\n")
	}
	sb.WriteString("  artifacts:\n")
	sb.WriteString("    when: always\n")
	sb.WriteString("    paths:\n")
	sb.WriteString("      - semar-report/\n")
	sb.WriteString("    reports:\n")
	sb.WriteString("      junit: semar-report/junit.xml\n")
	return sb.String()
}

func semarRunCommand(cfg ResolvedConfig) string {
	parts := []string{"semar", "run"}
	if cfg.Suite != "" {
		parts = append(parts, "--suite", cfg.Suite)
	} else {
		parts = append(parts, "--all")
	}
	if cfg.Env != "" {
		parts = append(parts, "--env", cfg.Env)
	}
	parts = append(parts, "--retries", fmt.Sprintf("%d", cfg.Retries), "--ci", "--report-dir", "semar-report")
	return strings.Join(parts, " ")
}

func yamlSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

func sortedUnique(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}
