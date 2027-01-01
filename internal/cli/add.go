package cli

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/polar-gosling/gosling/internal/lockbox"
	"github.com/spf13/cobra"
)

var (
	eggType     string
	eggProvider string
	eggRegion   string
	eggFolderID string
	jobSchedule string
	interactive bool
)

// addCmd represents the add command
var addCmd = &cobra.Command{
	Use:   "add",
	Short: "Add configurations to the Nest repository",
	Long:  `Add Egg configurations or Job definitions to the Nest repository.`,
}

// addEggCmd represents the add egg command
var addEggCmd = &cobra.Command{
	Use:   "egg <name>",
	Short: "Add a new Egg configuration",
	Long: `Add a new Egg configuration for a managed repository.

An Egg represents a single managed repository with its runner configuration.
The configuration file will be created at Eggs/<name>/config.fly

Example:
  gosling add egg my-app --type vm --provider yandex
  gosling add egg api-service --type serverless --provider aws`,
	Args: cobra.ExactArgs(1),
	RunE: runAddEgg,
}

// addUFCmd represents the add uf command
var addUFCmd = &cobra.Command{
	Use:   "uf",
	Short: "Add a default UglyFox configuration",
	Long: `Add a default UglyFox configuration to UF/config.fly.

Creates UF/config.fly with a starter uglyfox block (defaultUglyfox) including
pruning policies and a default runners_condition.

Example:
  gosling add uf`,
	Args: cobra.NoArgs,
	RunE: runAddUF,
}

// addMGCmd represents the add mg command
var addMGCmd = &cobra.Command{
	Use:   "mg",
	Short: "Add a default MotherGoose configuration",
	Long: `Add a default MotherGoose infrastructure configuration to MG/config.fly.

Creates MG/config.fly with a starter mothergoose block (defaultMothergoose) including
API gateway, workers, message queues, triggers, database, storage, and service accounts.

Example:
  gosling add mg`,
	Args: cobra.NoArgs,
	RunE: runAddMG,
}

// addJobCmd represents the add job command
var addJobCmd = &cobra.Command{
	Use:   "job <name>",
	Short: "Add a new Job definition",
	Long: `Add a new self-management Job definition.

Jobs are automated tasks that maintain the Nest repository and runner infrastructure.
The job file will be created at Jobs/<name>.fly

Example:
  gosling add job rotate-secrets --schedule "0 2 * * *"
  gosling add job update-runners`,
	Args: cobra.ExactArgs(1),
	RunE: runAddJob,
}

func init() {
	rootCmd.AddCommand(addCmd)
	addCmd.AddCommand(addEggCmd)
	addCmd.AddCommand(addJobCmd)
	addCmd.AddCommand(addUFCmd)
	addCmd.AddCommand(addMGCmd)

	// Egg flags
	addEggCmd.Flags().StringVarP(&eggType, "type", "t", "vm", "Runner type: vm or serverless")
	addEggCmd.Flags().StringVarP(&eggProvider, "provider", "p", "yandex", "Cloud provider: yandex or aws")
	addEggCmd.Flags().StringVarP(&eggRegion, "region", "r", "", "Cloud region (e.g., ru-central1-a, us-east-1)")
	addEggCmd.Flags().StringVar(&eggFolderID, "folder-id", "", "Yandex Cloud folder ID (for interactive secret store creation)")
	addEggCmd.Flags().BoolVarP(&interactive, "interactive", "i", false, "Interactive mode")

	// Job flags
	addJobCmd.Flags().StringVarP(&jobSchedule, "schedule", "s", "", "Cron schedule expression")
	addJobCmd.Flags().BoolVarP(&interactive, "interactive", "i", false, "Interactive mode")
}

func runAddEgg(cmd *cobra.Command, args []string) error {
	eggName := args[0]

	// Validate egg name
	if !isValidName(eggName) {
		return fmt.Errorf("invalid egg name: must contain only alphanumeric characters, hyphens, and underscores")
	}

	// Validate type
	if eggType != "vm" && eggType != "serverless" {
		return fmt.Errorf("invalid type: must be 'vm' or 'serverless'")
	}

	// Validate provider
	if eggProvider != "yandex" && eggProvider != "aws" {
		return fmt.Errorf("invalid provider: must be 'yandex' or 'aws'")
	}

	// Enforce Yandex Cloud Lockbox naming constraint (/[-_0-9a-z]*/) for Yandex eggs
	if eggProvider == "yandex" {
		if err := lockbox.ValidateYCLockboxNaming(eggName); err != nil {
			return err
		}
	}

	// Set default region if not provided
	if eggRegion == "" {
		if eggProvider == "yandex" {
			eggRegion = "ru-central1-a"
		} else {
			eggRegion = "us-east-1"
		}
	}

	// Interactive secret store flow
	var secretURIs map[string]string
	if interactive {
		uris, err := runInteractiveSecretFlow(eggName, eggProvider, eggRegion, eggFolderID)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Warning: secret store setup failed: %v\n", err)
			fmt.Fprintln(os.Stderr, "Falling back to placeholder secret URIs.")
			// secretURIs stays nil → placeholder mode
		} else {
			secretURIs = uris
		}
	}

	// Find Nest root
	nestRoot, err := findNestRoot()
	if err != nil {
		return fmt.Errorf("not in a Nest repository: %w\nRun 'gosling init' to create a new Nest repository", err)
	}

	// Create Egg directory
	eggDir := filepath.Join(nestRoot, "Eggs", eggName)
	if err := os.MkdirAll(eggDir, 0755); err != nil {
		return fmt.Errorf("failed to create Egg directory: %w", err)
	}

	// Create config.fly
	configPath := filepath.Join(eggDir, "config.fly")
	if _, err := os.Stat(configPath); err == nil {
		return fmt.Errorf("egg configuration already exists at %s", configPath)
	}

	configContent := generateEggConfig(eggName, eggType, eggProvider, eggRegion, secretURIs)
	if err := os.WriteFile(configPath, []byte(configContent), 0644); err != nil {
		return fmt.Errorf("failed to create config.fly: %w", err)
	}

	fmt.Printf("✅ Created Egg configuration: %s\n", configPath)
	fmt.Println("\nNext steps:")
	fmt.Println("  1. Edit the configuration file to customize settings")
	if secretURIs == nil {
		fmt.Println("  2. Set up secret store: gosling lockbox create")
	}
	fmt.Println("  3. Validate: gosling validate")
	fmt.Println("  4. Deploy: gosling deploy")

	return nil
}

// storeFactory creates a SecretStore for the given provider configuration.
// This is a package-level variable to allow test injection.
var storeFactory = func(ctx context.Context, provider, folderID, region string) (lockbox.SecretStore, error) {
	return newSecretStore(ctx, provider, folderID, region)
}

// runInteractiveSecretFlow guides the user through secret store setup.
// Returns a map of secret URIs keyed by RequiredEntries keys, or nil for placeholder mode.
func runInteractiveSecretFlow(eggName, provider, region, folderID string) (map[string]string, error) {
	return runInteractiveSecretFlowWithReader(os.Stdin, eggName, provider, region, folderID)
}

// runInteractiveSecretFlowWithReader is the testable core of the interactive secret flow.
// It reads user input from r instead of os.Stdin.
func runInteractiveSecretFlowWithReader(r io.Reader, eggName, provider, region, folderID string) (map[string]string, error) {
	reader := bufio.NewReader(r)

	fmt.Print("Does a secret store already exist? [y/n]: ")
	answer, err := reader.ReadString('\n')
	if err != nil {
		return nil, fmt.Errorf("reading input: %w", err)
	}
	answer = strings.TrimSpace(strings.ToLower(answer))

	if answer == "y" || answer == "yes" {
		// Existing secret store — prompt for identifier
		var prompt string
		if provider == "yandex" {
			prompt = "Enter secret ID: "
		} else {
			prompt = "Enter secret name: "
		}
		fmt.Print(prompt)
		identifier, err := reader.ReadString('\n')
		if err != nil {
			return nil, fmt.Errorf("reading input: %w", err)
		}
		identifier = strings.TrimSpace(identifier)
		if identifier == "" {
			return nil, fmt.Errorf("secret identifier cannot be empty")
		}
		return lockbox.GenerateAllURIs(provider, identifier), nil
	}

	// No existing secret store — offer to create one
	fmt.Print("Create one now? [y/n]: ")
	createAnswer, err := reader.ReadString('\n')
	if err != nil {
		return nil, fmt.Errorf("reading input: %w", err)
	}
	createAnswer = strings.TrimSpace(strings.ToLower(createAnswer))

	if createAnswer == "y" || createAnswer == "yes" {
		// Validate folder-id for Yandex
		if provider == "yandex" && folderID == "" {
			return nil, fmt.Errorf("--folder-id is required for Yandex Cloud secret store creation")
		}

		params := lockbox.CreateParams{
			Provider: provider,
			EggName:  eggName,
			FolderID: folderID,
			Region:   region,
		}

		if err := lockbox.ValidateCreateInput(params); err != nil {
			return nil, fmt.Errorf("invalid input for secret store creation: %w", err)
		}

		entries, err := promptSecretEntries(reader, os.Stdout, true, nil)
		if err != nil {
			return nil, err
		}
		params.Entries = entries

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		store, err := storeFactory(ctx, provider, folderID, region)
		if err != nil {
			return nil, err
		}

		result, err := store.Create(ctx, params)
		if err != nil {
			return nil, err
		}

		fmt.Printf("✅ Created secret store (ID: %s)\n", result.ID)
		for _, key := range lockbox.RequiredEntries() {
			fmt.Printf("  %s\n", result.URIs[key])
		}
		return result.URIs, nil
	}

	// User declined — return nil for placeholder mode
	fmt.Println("Skipping secret store creation. Placeholder URIs will be used.")
	fmt.Println("Remember to set up secrets before deploying: gosling lockbox create")
	return nil, nil
}

func runAddJob(cmd *cobra.Command, args []string) error {
	jobName := args[0]

	// Validate job name
	if !isValidName(jobName) {
		return fmt.Errorf("invalid job name: must contain only alphanumeric characters, hyphens, and underscores")
	}

	// Find Nest root
	nestRoot, err := findNestRoot()
	if err != nil {
		return fmt.Errorf("not in a Nest repository: %w\nRun 'gosling init' to create a new Nest repository", err)
	}

	// Create job file
	jobPath := filepath.Join(nestRoot, "Jobs", fmt.Sprintf("%s.fly", jobName))
	if _, err := os.Stat(jobPath); err == nil {
		return fmt.Errorf("Job definition already exists at %s", jobPath)
	}

	jobContent := generateJobConfig(jobName, jobSchedule)
	if err := os.WriteFile(jobPath, []byte(jobContent), 0644); err != nil {
		return fmt.Errorf("failed to create job file: %w", err)
	}

	fmt.Printf("✅ Created Job definition: %s\n", jobPath)
	fmt.Println("\nNext steps:")
	fmt.Println("  1. Edit the job file to define the script and configuration")
	fmt.Println("  2. Validate: gosling validate")
	fmt.Println("  3. Deploy: gosling deploy")

	return nil
}

func runAddUF(cmd *cobra.Command, args []string) error {
	nestRoot, err := findNestRoot()
	if err != nil {
		return fmt.Errorf("not in a Nest repository: %w\nRun 'gosling init' to create a new Nest repository", err)
	}

	ufDir := filepath.Join(nestRoot, "UF")
	if err := os.MkdirAll(ufDir, 0755); err != nil {
		return fmt.Errorf("failed to create UF directory: %w", err)
	}

	configPath := filepath.Join(ufDir, "config.fly")
	if _, err := os.Stat(configPath); err == nil {
		return fmt.Errorf("UF configuration already exists at %s", configPath)
	}

	if err := os.WriteFile(configPath, []byte(defaultUglyFoxConfig()), 0644); err != nil {
		return fmt.Errorf("failed to create UF/config.fly: %w", err)
	}

	fmt.Printf("✅ Created UF/config.fly (defaultUglyfox): %s\n", configPath)
	fmt.Println("\nNext steps:")
	fmt.Println("  1. Edit eggs_entities to list your egg names")
	fmt.Println("  2. Tune pruning thresholds and pool sizes")
	fmt.Println("  3. Validate: gosling validate")

	return nil
}

func runAddMG(cmd *cobra.Command, args []string) error {
	nestRoot, err := findNestRoot()
	if err != nil {
		return fmt.Errorf("not in a Nest repository: %w\nRun 'gosling init' to create a new Nest repository", err)
	}

	mgDir := filepath.Join(nestRoot, "MG")
	if err := os.MkdirAll(mgDir, 0755); err != nil {
		return fmt.Errorf("failed to create MG directory: %w", err)
	}

	configPath := filepath.Join(mgDir, "config.fly")
	if _, err := os.Stat(configPath); err == nil {
		return fmt.Errorf("MG configuration already exists at %s", configPath)
	}

	if err := os.WriteFile(configPath, []byte(defaultMotherGooseConfig()), 0644); err != nil {
		return fmt.Errorf("failed to create MG/config.fly: %w", err)
	}

	fmt.Printf("✅ Created MG/config.fly (defaultMothergoose): %s\n", configPath)
	fmt.Println("\nNext steps:")
	fmt.Println("  1. Set resource names to match your cloud environment")
	fmt.Println("  2. Configure service account roles for your cloud provider")
	fmt.Println("  3. Validate: gosling validate")

	return nil
}

func generateEggConfig(name, runnerType, provider, region string, secretURIs map[string]string) string {
	// Determine default resources based on type
	cpu := 2
	memory := 4096
	disk := 20
	concurrent := 3

	if runnerType == "serverless" {
		cpu = 1
		memory = 2048
		disk = 10
		concurrent = 1
	}

	// Build secret attributes block
	var secretBlock string
	if len(secretURIs) > 0 {
		// Real URIs — no TODO comments
		secretBlock = fmt.Sprintf(`  gitlab_token_secret   = %q
  gitlab_webhook_secret = %q
  git_repo_url_secret   = %q`,
			secretURIs["runner-token"],
			secretURIs["webhook-secret"],
			secretURIs["repo-url"],
		)
	} else {
		// Placeholder URIs with TODO comments
		var scheme string
		if provider == "yandex" {
			scheme = "yc-lockbox"
		} else {
			scheme = "aws-sm"
		}
		secretBlock = fmt.Sprintf(`  # TODO: Configure secret store — run 'gosling lockbox create' to provision
  gitlab_token_secret   = "%s://TODO-set-secret-id/runner-token"
  # TODO: Configure secret store — run 'gosling lockbox create' to provision
  gitlab_webhook_secret = "%s://TODO-set-secret-id/webhook-secret"
  # TODO: Configure secret store — run 'gosling lockbox create' to provision
  git_repo_url_secret   = "%s://TODO-set-secret-id/repo-url"`,
			scheme, scheme, scheme,
		)
	}

	return fmt.Sprintf(`# Egg Configuration: %s
# Runner Type: %s
# Cloud Provider: %s

egg "%s" {
  type = "%s"

  cloud {
    provider = "%s"
    region   = "%s"
  }

  resources {
    cpu    = %d
    memory = %d  # MB
    disk   = %d  # GB
  }

  runner {
    tags       = ["docker", "linux"]
    concurrent = %d
    idle_timeout = "10m"
  }

  gitlab {
    # TODO: Set your GitLab project ID
    project_id = 0
  }

%s

  environment {
    DOCKER_DRIVER = "overlay2"
    # Add custom environment variables here
  }
}
`, name, runnerType, provider, name, runnerType, provider, region, cpu, memory, disk, concurrent, secretBlock)
}

func generateJobConfig(name, schedule string) string {
	scheduleComment := ""
	scheduleValue := ""

	if schedule != "" {
		scheduleValue = fmt.Sprintf("\n  schedule = %q", schedule)
	} else {
		scheduleComment = "\n  # TODO: Set cron schedule expression (e.g., \"0 2 * * *\" for daily at 2 AM)"
		scheduleValue = "\n  # schedule = \"0 2 * * *\""
	}

	return fmt.Sprintf(`# Job Definition: %s
# Self-management task for Nest repository

job "%s" {%s%s

  runner {
    type = "vm"
    tags = ["privileged"]
  }

  script = <<-EOT
    #!/bin/bash
    set -e

    # TODO: Add your job script here
    echo "Running job: %s"

    # Example: Rotate secrets
    # gosling rotate-tokens --all

    # Example: Update runner images
    # gosling update-images --latest
  EOT

  on_failure {
    # TODO: Add notification email addresses
    notify = ["ops@example.com"]
  }
}
`, name, name, scheduleComment, scheduleValue, name)
}

func isValidName(name string) bool {
	if name == "" {
		return false
	}
	for _, ch := range name {
		if !((ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '-' || ch == '_') {
			return false
		}
	}
	return true
}

func findNestRoot() (string, error) {
	// Start from current directory and walk up
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}

	for {
		// Check if this directory has Eggs, Jobs, UF and MG subdirectories
		eggsPath := filepath.Join(dir, "Eggs")
		jobsPath := filepath.Join(dir, "Jobs")
		ufPath := filepath.Join(dir, "UF")
		mgPath := filepath.Join(dir, "MG")

		eggsInfo, eggsErr := os.Stat(eggsPath)
		jobsInfo, jobsErr := os.Stat(jobsPath)
		ufInfo, ufErr := os.Stat(ufPath)
		mgInfo, mgErr := os.Stat(mgPath)

		if eggsErr == nil && eggsInfo.IsDir() &&
			jobsErr == nil && jobsInfo.IsDir() &&
			mgErr == nil && mgInfo.IsDir() &&
			ufErr == nil && ufInfo.IsDir() {
			return dir, nil
		}

		// Move up one directory
		parent := filepath.Dir(dir)
		if parent == dir {
			// Reached root without finding Nest
			return "", fmt.Errorf("Nest repository not found")
		}
		dir = parent
	}
}
