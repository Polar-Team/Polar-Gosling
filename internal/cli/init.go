package cli

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
)

var (
	initPath   string
	remoteName string
	remoteURL  string
	branchName string
)

// initCmd represents the init command
var initCmd = &cobra.Command{
	Use:   "init [path]",
	Short: "Initialize a new Nest repository",
	Long: `Initialize a new Nest repository with the standard directory structure.

The Nest repository will contain:
  - Eggs/     : Managed repository configurations
  - Jobs/     : Self-management task definitions
  - UF/       : UglyFox configuration for runner lifecycle management

Example:
  gosling init
  gosling init /path/to/nest
  gosling init --path /path/to/nest`,
	Args: cobra.MaximumNArgs(1),
	RunE: runInit,
}

func init() {
	rootCmd.AddCommand(initCmd)
	initCmd.Flags().StringVarP(&initPath, "path", "p", "", "Path to initialize Nest repository (default: current directory)")
	initCmd.Flags().StringVar(&remoteName, "remote-name", "origin", "Name for the upstream remote")
	initCmd.Flags().StringVar(&remoteURL, "remote-url", "", "URL for the upstream remote repository")
	initCmd.Flags().StringVar(&branchName, "branch", "main", "Default branch name")
}

// isTerminal reports whether stdin is connected to a terminal.
// It is a variable so tests can override the check.
var isTerminal = func() bool {
	fi, err := os.Stdin.Stat()
	if err != nil {
		return false
	}
	return fi.Mode()&os.ModeCharDevice != 0
}

// promptWithDefault prints a prompt to stdout and reads a line from stdin.
// If the user input is empty or whitespace-only, it returns defaultVal.
func promptWithDefault(prompt, defaultVal string) string {
	fmt.Print(prompt)
	scanner := bufio.NewScanner(os.Stdin)
	if scanner.Scan() {
		input := strings.TrimSpace(scanner.Text())
		if input != "" {
			return input
		}
	}
	return defaultVal
}

// initGitRepo initializes a new Git repository in the given directory.
func initGitRepo(dir string) error {
	var stderr bytes.Buffer
	cmd := exec.Command("git", "init")
	cmd.Dir = dir
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return fmt.Errorf("failed to initialize git repository: %v: %s", err, msg)
		}
		return fmt.Errorf("failed to initialize git repository: %v", err)
	}
	return nil
}

// addGitRemote adds a named remote to the git repository at dir.
func addGitRemote(dir, name, url string) error {
	var stderr bytes.Buffer
	cmd := exec.Command("git", "remote", "add", name, url)
	cmd.Dir = dir
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return fmt.Errorf("failed to add upstream remote: %w: %s", err, msg)
		}
		return fmt.Errorf("failed to add upstream remote: %w", err)
	}
	return nil
}

// remoteConfig holds the result of upstream remote configuration so that
// the caller can tailor success output and next-steps messaging.
type remoteConfig struct {
	Configured bool   // true when a remote was actually added
	Name       string // remote name (e.g. "main")
	URL        string // remote URL
	Branch     string // branch name (e.g. "main")
}

// configureUpstreamRemote handles upstream remote configuration for the Nest repository.
// It uses flag values directly if --remote-url is provided, otherwise falls back to
// interactive prompts when stdin is a terminal, or silently skips in non-interactive mode.
//
// Note: branchName is captured here for the confirmation message and future use
// (e.g., `git push -u <remote> <branch>` in next-steps output) but is not passed
// to any git command at this stage — `git remote add` does not accept a branch argument.
func configureUpstreamRemote(dir string) (remoteConfig, error) {
	var name, url, branch string

	if remoteURL != "" {
		// Flag-based: use flag values directly, skip prompts
		name = remoteName
		url = remoteURL
		branch = branchName
	} else if isTerminal() {
		// Interactive: prompt for remote name, URL, and branch
		name = promptWithDefault(fmt.Sprintf("  Remote name [%s]: ", remoteName), remoteName)
		url = promptWithDefault("  Remote URL: ", "")
		if url == "" {
			fmt.Println("  No remote URL provided — skipping upstream remote configuration.")
			return remoteConfig{}, nil
		}
		branch = promptWithDefault(fmt.Sprintf("  Branch name [%s]: ", branchName), branchName)
	} else {
		// Non-terminal, no flag: skip silently
		return remoteConfig{}, nil
	}

	if err := addGitRemote(dir, name, url); err != nil {
		return remoteConfig{}, err
	}

	fmt.Printf("  ✓ Configured upstream remote \"%s\" → %s (branch: %s)\n", name, url, branch)
	return remoteConfig{Configured: true, Name: name, URL: url, Branch: branch}, nil
}

func runInit(cmd *cobra.Command, args []string) error {
	// Determine the target path
	targetPath := initPath
	if len(args) > 0 {
		targetPath = args[0]
	}
	if targetPath == "" {
		var err error
		targetPath, err = os.Getwd()
		if err != nil {
			return fmt.Errorf("failed to get current directory: %w", err)
		}
	}

	// Convert to absolute path
	absPath, err := filepath.Abs(targetPath)
	if err != nil {
		return fmt.Errorf("failed to resolve path: %w", err)
	}

	fmt.Printf("Initializing Nest repository at: %s\n", absPath)

	// Create directory structure
	dirs := []string{
		filepath.Join(absPath, "Eggs"),
		filepath.Join(absPath, "Jobs"),
		filepath.Join(absPath, "UF"),
		filepath.Join(absPath, "MG"),
	}

	for _, dir := range dirs {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return fmt.Errorf("failed to create directory %s: %w", dir, err)
		}
		fmt.Printf("  ✓ Created %s/\n", filepath.Base(dir))
	}

	// Create UF/config.fly with default UglyFox configuration
	ufConfigPath := filepath.Join(absPath, "UF", "config.fly")
	if err := os.WriteFile(ufConfigPath, []byte(defaultUglyFoxConfig()), 0644); err != nil {
		return fmt.Errorf("failed to create UF/config.fly: %w", err)
	}
	fmt.Println("  ✓ Created UF/config.fly (defaultUglyfox)")

	// Create MG/config.fly with default MotherGoose configuration
	mgConfigPath := filepath.Join(absPath, "MG", "config.fly")
	if err := os.WriteFile(mgConfigPath, []byte(defaultMotherGooseConfig()), 0644); err != nil {
		return fmt.Errorf("failed to create MG/config.fly: %w", err)
	}
	fmt.Println("  ✓ Created MG/config.fly (defaultMothergoose)")

	// Create README.md
	readmePath := filepath.Join(absPath, "README.md")
	readmeContent := `# Nest Repository

This is a Nest repository for GitOps-based CI/CD runner orchestration.

## Directory Structure

- **Eggs/**: Contains configuration files for managed repositories (Eggs)
  - Single projects: ` + "`Eggs/{project-name}/config.fly`" + `
  - Grouped projects: ` + "`Eggs/{bucket-name}/config.fly`" + ` (EggsBucket)

- **Jobs/**: Contains self-management task definitions
  - Format: ` + "`Jobs/{job-name}.fly`" + `
  - Examples: secret rotation, runner updates, Nest maintenance

- **UF/**: Contains UglyFox configuration
  - ` + "`UF/config.fly`" + `: Runner pruning policies and lifecycle management

## Getting Started

1. Add an Egg configuration:
` + "   ```bash" + `
   gosling add egg my-app --type vm
` + "   ```" + `

2. Add a self-management job:
` + "   ```bash" + `
   gosling add job rotate-secrets
` + "   ```" + `

3. Validate configurations:
` + "   ```bash" + `
   gosling validate
` + "   ```" + `

4. Deploy to cloud:
` + "   ```bash" + `
   gosling deploy
` + "   ```" + `

## Documentation

For more information, see the Gosling CLI documentation.
`

	if err := os.WriteFile(readmePath, []byte(readmeContent), 0644); err != nil {
		return fmt.Errorf("failed to create README.md: %w", err)
	}
	fmt.Println("  ✓ Created README.md")

	// Create .gitignore
	gitignorePath := filepath.Join(absPath, ".gitignore")
	gitignoreContent := `# Terraform/OpenTofu state files
*.tfstate
*.tfstate.*
.terraform/
.terraform.lock.hcl

# Sensitive files
*.secret
*.key
*.pem

# IDE files
.vscode/
.idea/
*.swp
*.swo
*~

# OS files
.DS_Store
Thumbs.db
`

	if err := os.WriteFile(gitignorePath, []byte(gitignoreContent), 0644); err != nil {
		return fmt.Errorf("failed to create .gitignore: %w", err)
	}
	fmt.Println("  ✓ Created .gitignore")

	// Initialize Git repository (skip if already initialized)
	gitDir := filepath.Join(absPath, ".git")
	if _, err := os.Stat(gitDir); os.IsNotExist(err) {
		if err := initGitRepo(absPath); err != nil {
			return err
		}
		fmt.Println("  ✓ Initialized Git repository")
	} else {
		fmt.Println("  ✓ Git repository already exists, skipping init")
	}

	// Configure upstream remote (only after successful git init)
	rc, err := configureUpstreamRemote(absPath)
	if err != nil {
		return err
	}

	fmt.Println("\n✅ Nest repository initialized successfully!")

	if rc.Configured {
		fmt.Printf("\n  Remote: %s → %s\n", rc.Name, rc.URL)
	}

	fmt.Println("\nNext steps:")
	step := 1
	if rc.Configured {
		fmt.Printf("  %d. Push to remote: git push -u %s %s\n", step, rc.Name, rc.Branch)
		step++
	} else {
		fmt.Printf("  %d. Add a remote: git remote add <name> <url>\n", step)
		step++
	}
	fmt.Printf("  %d. Add an Egg configuration: gosling add egg <name>\n", step)
	step++
	fmt.Printf("  %d. Customize UglyFox policies: edit UF/config.fly\n", step)
	step++
	fmt.Printf("  %d. Customize MotherGoose infra: edit MG/config.fly\n", step)
	step++
	fmt.Printf("  %d. Validate your configuration: gosling validate\n", step)

	return nil
}

func defaultUglyFoxConfig() string {
	return `# UglyFox Configuration
# Runner lifecycle management: pruning policies and Apex/Nadir pool rules

uglyfox "default" {
  mothergoose = "default"

  pruning {
    failed_threshold = 3
    max_age          = "24h"
    check_interval   = "5m"
  }

  runners_condition "default" {
    eggs_entities = ["my-app"]

    apex {
      max_count        = 5
      min_count        = 1
      cpu_threshold    = 80
      memory_threshold = 70
    }

    nadir {
      max_count    = 3
      min_count    = 0
      idle_timeout = "30m"
    }
  }

  policies {
    rule "terminate_old_failed" {
      condition = "failed_count >= 3 AND age > 1h"
      action    = "terminate"
    }
  }
}
`
}

func defaultMotherGooseConfig() string {
	return `# MotherGoose Infrastructure Configuration
# Cloud provider, API Gateway, serverless containers, queues, triggers, database, storage

mothergoose "default" {
  cloud {
    provider     = "yandex"
    yc_folder_id = "b1gxxxxxxxxxxxxxxx"
    yc_cloud_id  = "b1gyyyyyyyyyyyyyyy"
  }

  api_gateway {
    name            = "polar-gosling-gw"
    description     = "Main API gateway"
    service_account = "mg-sa"
  }

  fastapi_app {
    name              = "mothergoose-api"
    image             = "ghcr.io/polar-team/mothergoose:latest"
    memory            = 512
    cores             = 1
    execution_timeout = "60s"
    concurrency       = 4
    service_account   = "mg-sa"
  }

  celery_workers {
    memory            = 1024
    cores             = 2
    execution_timeout = "300s"
    concurrency       = 2
  }

  git_sync_trigger {
    schedule        = "*/5 * * * *"
    service_account = "mg-sa"
  }

  mothergoose_queues {
    task_queue {
      name               = "mg-tasks"
      visibility_timeout = 30
      message_retention  = 86400
    }
    dlq {
      name              = "mg-tasks-dlq"
      message_retention = 86400
    }
  }

  database {
    name            = "polar-gosling-db"
    type            = "ydb"
    serverless_mode = true
  }

  storage {
    bucket_name = "polar-gosling-storage"
    region      = "ru-central1"
  }

  service_account "mg-sa" {
    description = "MotherGoose service account"
    roles = [
      "lockbox.payloadViewer",
      "ydb.editor",
      "ymq.admin",
      "storage.editor",
      "container-registry.images.puller",
      "serverless.containers.invoker",
    ]
  }

  service_account "uf-sa" {
    description = "UglyFox service account"
    roles = [
      "lockbox.payloadViewer",
      "ydb.viewer",
      "ymq.admin",
      "container-registry.images.puller",
    ]
  }
}
`
}
