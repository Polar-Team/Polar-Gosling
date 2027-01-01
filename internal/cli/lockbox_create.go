package cli

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/polar-gosling/gosling/internal/lockbox"
	"github.com/spf13/cobra"
)

var (
	createProvider      string
	createEggName       string
	createFolderID      string
	createRegion        string
	createRunnerToken   string
	createWebhookSecret string
	createRepoURL       string
)

var lockboxCreateCmd = &cobra.Command{
	Use:   "create",
	Short: "Create a new cloud secret store for an Egg",
	Long: `Create a new cloud secret store for an Egg configuration.

The secret store is created with three required entries (runner-token, webhook-secret,
repo-url). Values can be supplied via flags for non-interactive automation; any entry
not provided via flags is prompted interactively before creating the secret.
After creation, the generated Secret URIs are printed to stdout for use in config.fly.

Examples:
  gosling lockbox create --provider yandex --egg-name my-app --folder-id abc123
  gosling lockbox create --provider yandex --egg-name my-app --folder-id abc123 \
    --runner-token glrt-xxx --webhook-secret my-secret --repo-url https://gitlab.com/org/my-app.git
  gosling lockbox create --provider aws --egg-name my-app --region us-east-1`,
	RunE: runLockboxCreate,
}

func init() {
	lockboxCmd.AddCommand(lockboxCreateCmd)

	lockboxCreateCmd.Flags().StringVar(&createProvider, "provider", "", "Cloud provider: yandex or aws")
	lockboxCreateCmd.Flags().StringVar(&createEggName, "egg-name", "", "Name of the Egg")
	lockboxCreateCmd.Flags().StringVar(&createFolderID, "folder-id", "", "Yandex Cloud folder ID (required for yandex)")
	lockboxCreateCmd.Flags().StringVar(&createRegion, "region", "", "AWS region (optional, uses SDK default if omitted)")
	lockboxCreateCmd.Flags().StringVar(&createRunnerToken, "runner-token", "", "GitLab runner registration token (prompted if omitted)")
	lockboxCreateCmd.Flags().StringVar(&createWebhookSecret, "webhook-secret", "", "GitLab webhook secret (prompted if omitted)")
	lockboxCreateCmd.Flags().StringVar(&createRepoURL, "repo-url", "", "Git repository clone URL (prompted if omitted)")

	mustMarkRequired(lockboxCreateCmd, "provider")
	mustMarkRequired(lockboxCreateCmd, "egg-name")
}

func runLockboxCreate(cmd *cobra.Command, args []string) error {
	params := lockbox.CreateParams{
		Provider: createProvider,
		EggName:  createEggName,
		FolderID: createFolderID,
		Region:   createRegion,
	}

	if err := lockbox.ValidateCreateInput(params); err != nil {
		return err
	}

	inReader := cmd.InOrStdin()
	allowPrompt := isTerminal() || inReader != os.Stdin
	entries, err := promptSecretEntries(bufio.NewReader(inReader), os.Stderr, allowPrompt, map[string]string{
		"runner-token":   createRunnerToken,
		"webhook-secret": createWebhookSecret,
		"repo-url":       createRepoURL,
	})
	if err != nil {
		return err
	}
	params.Entries = entries

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	store, err := storeFactory(ctx, params.Provider, params.FolderID, params.Region)
	if err != nil {
		return err
	}

	result, err := store.Create(ctx, params)
	if err != nil {
		return err
	}

	// Print secret URIs to stdout, one per line
	for _, key := range lockbox.RequiredEntries() {
		if _, err := fmt.Fprintln(os.Stdout, result.URIs[key]); err != nil {
			return fmt.Errorf("Failed to write URI for %s to stdout: %w", key, err)
		}
	}
	return nil
}

func secretEntryPromptLabel(key string) string {
	switch key {
	case "runner-token":
		return "runner-token (GitLab runner registration token)"
	case "webhook-secret":
		return "webhook-secret (GitLab webhook secret)"
	case "repo-url":
		return "repo-url (Git repository clone URL)"
	default:
		return key
	}
}

// promptSecretEntries collects non-empty values for all lockbox.RequiredEntries(),
// using values from initial when present and prompting via reader/promptOut for any
// missing entries when allowPrompt is true.
func promptSecretEntries(reader *bufio.Reader, promptOut io.Writer, allowPrompt bool, initial map[string]string) (map[string]string, error) {
	entries := make(map[string]string, len(lockbox.RequiredEntries()))
	for _, key := range lockbox.RequiredEntries() {
		if val := strings.TrimSpace(initial[key]); val != "" {
			entries[key] = val
			continue
		}
		if !allowPrompt {
			return nil, fmt.Errorf("value for secret entry %q is required: provide --%s flag or run interactively", key, key)
		}
		for {
			_, _ = fmt.Fprintf(promptOut, "Enter %s: ", secretEntryPromptLabel(key))
			line, err := reader.ReadString('\n')
			val := strings.TrimSpace(line)
			if val != "" {
				entries[key] = val
				break
			}
			if err != nil {
				return nil, fmt.Errorf("value for secret entry %q must not be empty", key)
			}
			_, _ = fmt.Fprintf(promptOut, "  Value for %q cannot be empty.\n", key)
		}
	}
	return entries, nil
}

// newSecretStore creates the appropriate SecretStore based on provider.
// For Yandex Cloud, credentials are resolved from YC_IAM_TOKEN, YC_TOKEN,
// YC_OAUTH_TOKEN, YC_SERVICE_ACCOUNT_KEY_FILE, or YC_SERVICE_ACCOUNT_KEY,
// falling back to InstanceServiceAccount credentials on YC VMs/Containers.
func newSecretStore(ctx context.Context, provider, folderID, region string) (lockbox.SecretStore, error) {
	switch provider {
	case "yandex":
		store, err := lockbox.NewYCLockboxStore(ctx, folderID)
		if err != nil {
			return nil, fmt.Errorf("failed to initialize Yandex Cloud Lockbox: %w", err)
		}
		return store, nil
	case "aws":
		store, err := lockbox.NewAWSSecretsManagerStore(ctx, region)
		if err != nil {
			return nil, fmt.Errorf("failed to initialize AWS Secrets Manager: %w", err)
		}
		return store, nil
	default:
		return nil, fmt.Errorf("unsupported provider %q", provider)
	}
}
