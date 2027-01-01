package lockbox

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"strings"

	lockboxpb "github.com/yandex-cloud/go-genproto/yandex/cloud/lockbox/v1"
	ycsdk "github.com/yandex-cloud/go-sdk"
	"github.com/yandex-cloud/go-sdk/iamkey"
)

// Compile-time interface check.
var _ SecretStore = (*YCLockboxStore)(nil)

// ycAuthConfig holds Yandex Cloud SDK authentication and connection settings.
type ycAuthConfig struct {
	credentials ycsdk.Credentials
	endpoint    string
	plaintext   bool
}

// YCLockboxOption configures Yandex Cloud authentication and SDK initialization for YCLockboxStore.
type YCLockboxOption func(*ycAuthConfig) error

// WithCredentials configures YCLockboxStore with an explicit ycsdk.Credentials provider.
func WithCredentials(creds ycsdk.Credentials) YCLockboxOption {
	return func(cfg *ycAuthConfig) error {
		if creds == nil {
			return fmt.Errorf("Yandex Cloud credentials must not be nil")
		}
		cfg.credentials = creds
		return nil
	}
}

// WithIAMToken configures YCLockboxStore to authenticate using a Yandex Cloud IAM token.
func WithIAMToken(iamToken string) YCLockboxOption {
	return func(cfg *ycAuthConfig) error {
		iamToken = strings.TrimSpace(iamToken)
		if iamToken == "" {
			return fmt.Errorf("Yandex Cloud IAM token must not be empty")
		}
		cfg.credentials = ycsdk.NewIAMTokenCredentials(iamToken)
		return nil
	}
}

// WithOAuthToken configures YCLockboxStore to authenticate using a Yandex Passport OAuth token.
func WithOAuthToken(oauthToken string) YCLockboxOption {
	return func(cfg *ycAuthConfig) error {
		oauthToken = strings.TrimSpace(oauthToken)
		if oauthToken == "" {
			return fmt.Errorf("Yandex Cloud OAuth token must not be empty")
		}
		cfg.credentials = ycsdk.OAuthToken(oauthToken)
		return nil
	}
}

// WithServiceAccountKeyFile configures YCLockboxStore to authenticate using a
// Yandex Cloud service account authorized key JSON file.
func WithServiceAccountKeyFile(keyFile string) YCLockboxOption {
	return func(cfg *ycAuthConfig) error {
		keyFile = strings.TrimSpace(keyFile)
		if keyFile == "" {
			return fmt.Errorf("Yandex Cloud service account key file path must not be empty")
		}
		key, err := iamkey.ReadFromJSONFile(keyFile)
		if err != nil {
			return fmt.Errorf("read YC service account key file %q: %w", keyFile, err)
		}
		creds, err := ycsdk.ServiceAccountKey(key)
		if err != nil {
			return fmt.Errorf("parse YC service account key %q: %w", keyFile, err)
		}
		cfg.credentials = creds
		return nil
	}
}

// WithServiceAccountKeyJSON configures YCLockboxStore to authenticate using
// raw Yandex Cloud service account authorized key JSON bytes.
func WithServiceAccountKeyJSON(keyJSON []byte) YCLockboxOption {
	return func(cfg *ycAuthConfig) error {
		if len(bytes.TrimSpace(keyJSON)) == 0 {
			return fmt.Errorf("Yandex Cloud service account key JSON must not be empty")
		}
		key, err := iamkey.ReadFromJSONBytes(keyJSON)
		if err != nil {
			return fmt.Errorf("read YC service account key JSON: %w", err)
		}
		creds, err := ycsdk.ServiceAccountKey(key)
		if err != nil {
			return fmt.Errorf("parse YC service account key JSON: %w", err)
		}
		cfg.credentials = creds
		return nil
	}
}

// WithServiceAccountKey configures YCLockboxStore to authenticate using a parsed iamkey.Key.
func WithServiceAccountKey(key *iamkey.Key) YCLockboxOption {
	return func(cfg *ycAuthConfig) error {
		if key == nil {
			return fmt.Errorf("Yandex Cloud service account key must not be nil")
		}
		creds, err := ycsdk.ServiceAccountKey(key)
		if err != nil {
			return fmt.Errorf("parse YC service account key: %w", err)
		}
		cfg.credentials = creds
		return nil
	}
}

// WithInstanceServiceAccount configures YCLockboxStore to authenticate using the
// Compute VM / Serverless Container metadata service.
func WithInstanceServiceAccount() YCLockboxOption {
	return func(cfg *ycAuthConfig) error {
		cfg.credentials = ycsdk.InstanceServiceAccount()
		return nil
	}
}

// WithEndpoint configures a custom Yandex Cloud API endpoint (useful for testing or private clouds).
func WithEndpoint(endpoint string, plaintext bool) YCLockboxOption {
	return func(cfg *ycAuthConfig) error {
		endpoint = strings.TrimSpace(endpoint)
		if endpoint == "" {
			return fmt.Errorf("Yandex Cloud API endpoint must not be empty")
		}
		cfg.endpoint = endpoint
		cfg.plaintext = plaintext
		return nil
	}
}

// ResolveYCCredentials selects Yandex Cloud SDK credentials from standard environment
// variables (YC_IAM_TOKEN, YC_TOKEN, YC_OAUTH_TOKEN, YC_SERVICE_ACCOUNT_KEY_FILE,
// YC_SERVICE_ACCOUNT_KEY), falling back to Compute/Serverless instance metadata
// service account authentication.
func ResolveYCCredentials() (ycsdk.Credentials, error) {
	if iamToken := strings.TrimSpace(os.Getenv("YC_IAM_TOKEN")); iamToken != "" {
		return ycsdk.NewIAMTokenCredentials(iamToken), nil
	}
	if iamToken := strings.TrimSpace(os.Getenv("YC_TOKEN")); iamToken != "" {
		return ycsdk.NewIAMTokenCredentials(iamToken), nil
	}
	if oauthToken := strings.TrimSpace(os.Getenv("YC_OAUTH_TOKEN")); oauthToken != "" {
		return ycsdk.OAuthToken(oauthToken), nil
	}
	if keyFile := strings.TrimSpace(os.Getenv("YC_SERVICE_ACCOUNT_KEY_FILE")); keyFile != "" {
		key, err := iamkey.ReadFromJSONFile(keyFile)
		if err != nil {
			return nil, fmt.Errorf("read YC service account key file %q: %w", keyFile, err)
		}
		creds, err := ycsdk.ServiceAccountKey(key)
		if err != nil {
			return nil, fmt.Errorf("parse YC service account key %q: %w", keyFile, err)
		}
		return creds, nil
	}
	if keyJSON := strings.TrimSpace(os.Getenv("YC_SERVICE_ACCOUNT_KEY")); keyJSON != "" {
		key, err := iamkey.ReadFromJSONBytes([]byte(keyJSON))
		if err != nil {
			return nil, fmt.Errorf("read YC service account key from YC_SERVICE_ACCOUNT_KEY: %w", err)
		}
		creds, err := ycsdk.ServiceAccountKey(key)
		if err != nil {
			return nil, fmt.Errorf("parse YC service account key from YC_SERVICE_ACCOUNT_KEY: %w", err)
		}
		return creds, nil
	}
	return ycsdk.InstanceServiceAccount(), nil
}

// YCLockboxStore implements SecretStore for Yandex Cloud Lockbox.
type YCLockboxStore struct {
	sdk      *ycsdk.SDK
	folderID string
}

// NewYCLockboxStore creates and authenticates a new YCLockboxStore.
// When no credential option is supplied, credentials are resolved automatically
// via ResolveYCCredentials (environment variables with fallback to InstanceServiceAccount).
func NewYCLockboxStore(ctx context.Context, folderID string, opts ...YCLockboxOption) (*YCLockboxStore, error) {
	store := &YCLockboxStore{folderID: folderID}
	if err := store.Authenticate(ctx, opts...); err != nil {
		return nil, err
	}
	return store, nil
}

// NewYCLockboxStoreFromSDK creates a YCLockboxStore using a pre-configured Yandex Cloud SDK.
// Useful for testing or sharing an existing SDK instance.
func NewYCLockboxStoreFromSDK(sdk *ycsdk.SDK, folderID string) *YCLockboxStore {
	return &YCLockboxStore{sdk: sdk, folderID: folderID}
}

// NewYCLockboxStoreWithIAMToken creates a YCLockboxStore authenticated with an IAM token.
func NewYCLockboxStoreWithIAMToken(ctx context.Context, folderID, iamToken string) (*YCLockboxStore, error) {
	return NewYCLockboxStore(ctx, folderID, WithIAMToken(iamToken))
}

// NewYCLockboxStoreWithOAuthToken creates a YCLockboxStore authenticated with an OAuth token.
func NewYCLockboxStoreWithOAuthToken(ctx context.Context, folderID, oauthToken string) (*YCLockboxStore, error) {
	return NewYCLockboxStore(ctx, folderID, WithOAuthToken(oauthToken))
}

// NewYCLockboxStoreWithServiceAccountKeyFile creates a YCLockboxStore authenticated with a
// service account authorized key JSON file.
func NewYCLockboxStoreWithServiceAccountKeyFile(ctx context.Context, folderID, keyFile string) (*YCLockboxStore, error) {
	return NewYCLockboxStore(ctx, folderID, WithServiceAccountKeyFile(keyFile))
}

// NewYCLockboxStoreWithServiceAccountKeyJSON creates a YCLockboxStore authenticated with
// raw service account authorized key JSON bytes.
func NewYCLockboxStoreWithServiceAccountKeyJSON(ctx context.Context, folderID string, keyJSON []byte) (*YCLockboxStore, error) {
	return NewYCLockboxStore(ctx, folderID, WithServiceAccountKeyJSON(keyJSON))
}

// NewYCLockboxStoreWithInstanceServiceAccount creates a YCLockboxStore authenticated via
// the Compute VM / Serverless Container instance metadata service.
func NewYCLockboxStoreWithInstanceServiceAccount(ctx context.Context, folderID string) (*YCLockboxStore, error) {
	return NewYCLockboxStore(ctx, folderID, WithInstanceServiceAccount())
}

// Authenticate initializes (or re-initializes) the Yandex Cloud SDK client on YCLockboxStore.
// If no credential option is passed, credentials are resolved via ResolveYCCredentials.
func (s *YCLockboxStore) Authenticate(ctx context.Context, opts ...YCLockboxOption) error {
	if s == nil {
		return fmt.Errorf("YCLockboxStore must not be nil")
	}
	var authCfg ycAuthConfig
	for _, opt := range opts {
		if opt == nil {
			continue
		}
		if err := opt(&authCfg); err != nil {
			return fmt.Errorf("failed to configure Yandex Cloud authentication: %w", err)
		}
	}

	if authCfg.credentials == nil {
		creds, err := ResolveYCCredentials()
		if err != nil {
			return fmt.Errorf("failed to resolve Yandex Cloud credentials: %w", err)
		}
		authCfg.credentials = creds
	}

	sdk, err := ycsdk.Build(ctx, ycsdk.Config{
		Credentials: authCfg.credentials,
		Endpoint:    authCfg.endpoint,
		Plaintext:   authCfg.plaintext,
	})
	if err != nil {
		return fmt.Errorf("failed to initialize Yandex Cloud SDK: %w", err)
	}

	if s.sdk != nil {
		_ = s.sdk.Shutdown(ctx)
	}
	s.sdk = sdk
	return nil
}

// AuthenticateWithIAMToken authenticates the store using a Yandex Cloud IAM token.
func (s *YCLockboxStore) AuthenticateWithIAMToken(ctx context.Context, iamToken string) error {
	return s.Authenticate(ctx, WithIAMToken(iamToken))
}

// AuthenticateWithOAuthToken authenticates the store using a Yandex Passport OAuth token.
func (s *YCLockboxStore) AuthenticateWithOAuthToken(ctx context.Context, oauthToken string) error {
	return s.Authenticate(ctx, WithOAuthToken(oauthToken))
}

// AuthenticateWithServiceAccountKeyFile authenticates the store using a service account key JSON file.
func (s *YCLockboxStore) AuthenticateWithServiceAccountKeyFile(ctx context.Context, keyFile string) error {
	return s.Authenticate(ctx, WithServiceAccountKeyFile(keyFile))
}

// AuthenticateWithServiceAccountKeyJSON authenticates the store using raw service account key JSON bytes.
func (s *YCLockboxStore) AuthenticateWithServiceAccountKeyJSON(ctx context.Context, keyJSON []byte) error {
	return s.Authenticate(ctx, WithServiceAccountKeyJSON(keyJSON))
}

// AuthenticateWithInstanceServiceAccount authenticates the store using the instance metadata service.
func (s *YCLockboxStore) AuthenticateWithInstanceServiceAccount(ctx context.Context) error {
	return s.Authenticate(ctx, WithInstanceServiceAccount())
}

// Close shuts down the underlying Yandex Cloud SDK and closes open gRPC connections.
func (s *YCLockboxStore) Close(ctx context.Context) error {
	if s == nil || s.sdk == nil {
		return nil
	}
	err := s.sdk.Shutdown(ctx)
	s.sdk = nil
	return err
}

func (s *YCLockboxStore) ensureSDK() error {
	if s == nil || s.sdk == nil {
		return fmt.Errorf("Yandex Cloud SDK is not initialized: authenticate the store first")
	}
	return nil
}

// Create provisions a new Yandex Cloud Lockbox secret with the required entries.
func (s *YCLockboxStore) Create(ctx context.Context, params CreateParams) (*CreateResult, error) {
	if err := s.ensureSDK(); err != nil {
		return nil, err
	}
	if err := ValidateYCLockboxNaming(params.EggName); err != nil {
		return nil, err
	}
	if err := ValidateSecretEntries(params.Entries); err != nil {
		return nil, err
	}
	secretName := SecretNameForProvider("yandex", params.EggName)

	// Check for existing secret with the same name
	existing, err := s.findSecretByName(ctx, secretName)
	if err != nil {
		return nil, fmt.Errorf("checking for existing secret: %w", err)
	}
	if existing != nil {
		return nil, fmt.Errorf(
			"secret %q already exists in folder %s (id: %s). Use 'gosling lockbox verify --secret-id %s' to check its entries",
			secretName, s.folderID, existing.Id, existing.Id,
		)
	}

	// Build payload entries with provided non-empty values
	entries := make([]*lockboxpb.PayloadEntryChange, 0, len(requiredEntries))
	for _, key := range requiredEntries {
		entries = append(entries, &lockboxpb.PayloadEntryChange{
			Key:   key,
			Value: &lockboxpb.PayloadEntryChange_TextValue{TextValue: params.Entries[key]},
		})
	}

	op, err := s.sdk.WrapOperation(s.sdk.LockboxSecret().Secret().Create(ctx, &lockboxpb.CreateSecretRequest{
		FolderId: s.folderID,
		Name:     secretName,
		Labels: map[string]string{
			"polar-gosling": "true",
			"egg-name":      params.EggName,
		},
		VersionPayloadEntries: entries,
	}))
	if err != nil {
		return nil, fmt.Errorf("failed to create Lockbox secret: %w", err)
	}
	if err := op.Wait(ctx); err != nil {
		return nil, fmt.Errorf("waiting for Lockbox secret creation: %w", err)
	}
	res, err := op.Response()
	if err != nil {
		return nil, fmt.Errorf("getting Lockbox secret response: %w", err)
	}
	secret, ok := res.(*lockboxpb.Secret)
	if !ok {
		return nil, fmt.Errorf("unexpected response type %T from Lockbox secret creation", res)
	}

	return &CreateResult{
		ID:   secret.Id,
		URIs: GenerateAllURIs("yandex", secret.Id),
	}, nil
}

// List returns all Polar Gosling-tagged Lockbox secrets in the folder.
func (s *YCLockboxStore) List(ctx context.Context) ([]SecretInfo, error) {
	if err := s.ensureSDK(); err != nil {
		return nil, err
	}
	var results []SecretInfo
	pageToken := ""

	for {
		resp, err := s.sdk.LockboxSecret().Secret().List(ctx, &lockboxpb.ListSecretsRequest{
			FolderId:  s.folderID,
			PageSize:  1000,
			PageToken: pageToken,
		})
		if err != nil {
			return nil, fmt.Errorf("listing Lockbox secrets: %w", err)
		}

		for _, secret := range resp.Secrets {
			if secret.Labels["polar-gosling"] != "true" {
				continue
			}
			info := SecretInfo{
				Name:    secret.Name,
				ID:      secret.Id,
				EggName: secret.Labels["egg-name"],
			}
			if secret.CreatedAt != nil {
				info.CreatedAt = secret.CreatedAt.AsTime()
			}
			results = append(results, info)
		}

		if resp.NextPageToken == "" {
			break
		}
		pageToken = resp.NextPageToken
	}

	return results, nil
}

// Verify checks that a Lockbox secret exists and contains all RequiredEntries.
func (s *YCLockboxStore) Verify(ctx context.Context, secretRef string) (*VerifyResult, error) {
	if err := s.ensureSDK(); err != nil {
		return nil, err
	}
	payload, err := s.sdk.LockboxPayload().Payload().Get(ctx, &lockboxpb.GetPayloadRequest{
		SecretId: secretRef,
	})
	if err != nil {
		return nil, fmt.Errorf("retrieving Lockbox payload for secret %q: %w", secretRef, err)
	}

	presentKeys := make(map[string]bool, len(payload.Entries))
	for _, entry := range payload.Entries {
		presentKeys[entry.Key] = true
	}

	result := &VerifyResult{}
	for _, key := range requiredEntries {
		if presentKeys[key] {
			result.Present = append(result.Present, key)
		} else {
			result.Missing = append(result.Missing, key)
		}
	}

	return result, nil
}

// findSecretByName searches for a secret with the given name in the folder.
func (s *YCLockboxStore) findSecretByName(ctx context.Context, name string) (*lockboxpb.Secret, error) {
	pageToken := ""
	for {
		resp, err := s.sdk.LockboxSecret().Secret().List(ctx, &lockboxpb.ListSecretsRequest{
			FolderId:  s.folderID,
			PageSize:  1000,
			PageToken: pageToken,
		})
		if err != nil {
			return nil, err
		}
		for _, secret := range resp.Secrets {
			if secret.Name == name {
				return secret, nil
			}
		}
		if resp.NextPageToken == "" {
			break
		}
		pageToken = resp.NextPageToken
	}
	return nil, nil
}
