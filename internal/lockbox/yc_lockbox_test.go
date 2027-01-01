package lockbox

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	ycsdk "github.com/yandex-cloud/go-sdk"
	"github.com/yandex-cloud/go-sdk/iamkey"
)

// clearYCAuthEnv clears all Yandex Cloud authentication environment variables for a test.
func clearYCAuthEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"YC_IAM_TOKEN",
		"YC_TOKEN",
		"YC_OAUTH_TOKEN",
		"YC_SERVICE_ACCOUNT_KEY_FILE",
		"YC_SERVICE_ACCOUNT_KEY",
	} {
		t.Setenv(k, "")
	}
}

// generateTestServiceAccountKey creates a valid in-memory iamkey.Key and its JSON encoding.
func generateTestServiceAccountKey(t *testing.T) (*iamkey.Key, []byte) {
	t.Helper()
	privKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate RSA key: %v", err)
	}
	privPEM := pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(privKey),
	})
	key := &iamkey.Key{
		Id: "aje1234567890abcdef",
		Subject: &iamkey.Key_ServiceAccountId{
			ServiceAccountId: "aje0987654321fedcba",
		},
		PrivateKey: string(privPEM),
	}
	data, err := json.Marshal(key)
	if err != nil {
		t.Fatalf("marshal iamkey.Key: %v", err)
	}
	return key, data
}

func TestResolveYCCredentials_IAMToken(t *testing.T) {
	clearYCAuthEnv(t)
	t.Setenv("YC_IAM_TOKEN", "  t1.test-iam-token  ")

	creds, err := ResolveYCCredentials()
	if err != nil {
		t.Fatalf("ResolveYCCredentials failed: %v", err)
	}
	nonEx, ok := creds.(ycsdk.NonExchangeableCredentials)
	if !ok {
		t.Fatalf("expected NonExchangeableCredentials, got %T", creds)
	}
	resp, err := nonEx.IAMToken(context.Background())
	if err != nil {
		t.Fatalf("IAMToken failed: %v", err)
	}
	if resp.GetIamToken() != "t1.test-iam-token" {
		t.Errorf("IAMToken = %q, want %q", resp.GetIamToken(), "t1.test-iam-token")
	}
}

func TestResolveYCCredentials_YCTokenFallbackAndPrecedence(t *testing.T) {
	clearYCAuthEnv(t)
	t.Setenv("YC_TOKEN", "t1.from-yc-token")
	t.Setenv("YC_OAUTH_TOKEN", "y0_oauth_ignored")

	creds, err := ResolveYCCredentials()
	if err != nil {
		t.Fatalf("ResolveYCCredentials failed: %v", err)
	}
	nonEx, ok := creds.(ycsdk.NonExchangeableCredentials)
	if !ok {
		t.Fatalf("expected NonExchangeableCredentials, got %T", creds)
	}
	resp, err := nonEx.IAMToken(context.Background())
	if err != nil {
		t.Fatalf("IAMToken failed: %v", err)
	}
	if resp.GetIamToken() != "t1.from-yc-token" {
		t.Errorf("IAMToken = %q, want %q", resp.GetIamToken(), "t1.from-yc-token")
	}

	// YC_IAM_TOKEN takes precedence over YC_TOKEN
	t.Setenv("YC_IAM_TOKEN", "t1.from-yc-iam-token")
	creds, err = ResolveYCCredentials()
	if err != nil {
		t.Fatalf("ResolveYCCredentials failed: %v", err)
	}
	resp, err = creds.(ycsdk.NonExchangeableCredentials).IAMToken(context.Background())
	if err != nil {
		t.Fatalf("IAMToken failed: %v", err)
	}
	if resp.GetIamToken() != "t1.from-yc-iam-token" {
		t.Errorf("IAMToken = %q, want %q", resp.GetIamToken(), "t1.from-yc-iam-token")
	}
}

func TestResolveYCCredentials_OAuthToken(t *testing.T) {
	clearYCAuthEnv(t)
	t.Setenv("YC_OAUTH_TOKEN", "y0_test_oauth_token")

	creds, err := ResolveYCCredentials()
	if err != nil {
		t.Fatalf("ResolveYCCredentials failed: %v", err)
	}
	ex, ok := creds.(ycsdk.ExchangeableCredentials)
	if !ok {
		t.Fatalf("expected ExchangeableCredentials, got %T", creds)
	}
	req, err := ex.IAMTokenRequest()
	if err != nil {
		t.Fatalf("IAMTokenRequest failed: %v", err)
	}
	if req.GetYandexPassportOauthToken() != "y0_test_oauth_token" {
		t.Errorf("OAuth token = %q, want %q", req.GetYandexPassportOauthToken(), "y0_test_oauth_token")
	}
}

func TestResolveYCCredentials_ServiceAccountKeyFile(t *testing.T) {
	clearYCAuthEnv(t)
	key, _ := generateTestServiceAccountKey(t)
	keyPath := filepath.Join(t.TempDir(), "sa-key.json")
	if err := iamkey.WriteToJSONFile(keyPath, key); err != nil {
		t.Fatalf("WriteToJSONFile: %v", err)
	}
	t.Setenv("YC_SERVICE_ACCOUNT_KEY_FILE", keyPath)

	creds, err := ResolveYCCredentials()
	if err != nil {
		t.Fatalf("ResolveYCCredentials failed: %v", err)
	}
	ex, ok := creds.(ycsdk.ExchangeableCredentials)
	if !ok {
		t.Fatalf("expected ExchangeableCredentials, got %T", creds)
	}
	req, err := ex.IAMTokenRequest()
	if err != nil {
		t.Fatalf("IAMTokenRequest failed: %v", err)
	}
	if req.GetJwt() == "" {
		t.Error("expected non-empty signed JWT from service account key")
	}
}

func TestResolveYCCredentials_ServiceAccountKeyInlineJSON(t *testing.T) {
	clearYCAuthEnv(t)
	_, keyJSON := generateTestServiceAccountKey(t)
	t.Setenv("YC_SERVICE_ACCOUNT_KEY", string(keyJSON))

	creds, err := ResolveYCCredentials()
	if err != nil {
		t.Fatalf("ResolveYCCredentials failed: %v", err)
	}
	ex, ok := creds.(ycsdk.ExchangeableCredentials)
	if !ok {
		t.Fatalf("expected ExchangeableCredentials, got %T", creds)
	}
	req, err := ex.IAMTokenRequest()
	if err != nil {
		t.Fatalf("IAMTokenRequest failed: %v", err)
	}
	if req.GetJwt() == "" {
		t.Error("expected non-empty signed JWT from inline service account key JSON")
	}
}

func TestResolveYCCredentials_InstanceServiceAccountFallback(t *testing.T) {
	clearYCAuthEnv(t)

	// Start a mock GCE/YC metadata server to verify InstanceServiceAccount token retrieval.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Metadata-Flavor") != "Google" {
			http.Error(w, "missing Metadata-Flavor header", http.StatusForbidden)
			return
		}
		if r.URL.Path != "/computeMetadata/v1/instance/service-accounts/default/token" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"t1.metadata-token","expires_in":3600,"token_type":"Bearer"}`))
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse httptest URL: %v", err)
	}
	t.Setenv(ycsdk.InstanceMetadataOverrideEnvVar, u.Host)

	creds, err := ResolveYCCredentials()
	if err != nil {
		t.Fatalf("ResolveYCCredentials failed: %v", err)
	}
	nonEx, ok := creds.(ycsdk.NonExchangeableCredentials)
	if !ok {
		t.Fatalf("expected NonExchangeableCredentials, got %T", creds)
	}
	resp, err := nonEx.IAMToken(context.Background())
	if err != nil {
		t.Fatalf("metadata IAMToken failed: %v", err)
	}
	if resp.GetIamToken() != "t1.metadata-token" {
		t.Errorf("IAMToken = %q, want %q", resp.GetIamToken(), "t1.metadata-token")
	}
}

func TestResolveYCCredentials_InvalidKeyErrors(t *testing.T) {
	clearYCAuthEnv(t)
	t.Setenv("YC_SERVICE_ACCOUNT_KEY_FILE", filepath.Join(t.TempDir(), "nonexistent.json"))
	if _, err := ResolveYCCredentials(); err == nil {
		t.Error("expected error for nonexistent YC_SERVICE_ACCOUNT_KEY_FILE")
	}

	clearYCAuthEnv(t)
	t.Setenv("YC_SERVICE_ACCOUNT_KEY", "{not-valid-json")
	if _, err := ResolveYCCredentials(); err == nil {
		t.Error("expected error for malformed YC_SERVICE_ACCOUNT_KEY")
	}

	clearYCAuthEnv(t)
	// Valid JSON object, but missing key fields / private key
	t.Setenv("YC_SERVICE_ACCOUNT_KEY", `{"id":"aje123"}`)
	if _, err := ResolveYCCredentials(); err == nil {
		t.Error("expected error for incomplete YC_SERVICE_ACCOUNT_KEY")
	}
}

func TestYCLockboxStore_ConstructorsAndAuthMethods(t *testing.T) {
	clearYCAuthEnv(t)
	ctx := context.Background()
	key, keyJSON := generateTestServiceAccountKey(t)
	keyPath := filepath.Join(t.TempDir(), "sa-key.json")
	if err := iamkey.WriteToJSONFile(keyPath, key); err != nil {
		t.Fatalf("WriteToJSONFile: %v", err)
	}

	t.Run("NewYCLockboxStoreWithIAMToken", func(t *testing.T) {
		store, err := NewYCLockboxStoreWithIAMToken(ctx, "b1g-folder", "t1.iam-token")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		defer func() { _ = store.Close(ctx) }()
		if store.sdk == nil || store.folderID != "b1g-folder" {
			t.Fatal("store SDK or folderID not initialized")
		}
	})

	t.Run("NewYCLockboxStoreWithOAuthToken", func(t *testing.T) {
		store, err := NewYCLockboxStoreWithOAuthToken(ctx, "b1g-folder", "y0_oauth")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		defer func() { _ = store.Close(ctx) }()
		if store.sdk == nil {
			t.Fatal("store SDK not initialized")
		}
	})

	t.Run("NewYCLockboxStoreWithServiceAccountKeyFile", func(t *testing.T) {
		store, err := NewYCLockboxStoreWithServiceAccountKeyFile(ctx, "b1g-folder", keyPath)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		defer func() { _ = store.Close(ctx) }()
		if store.sdk == nil {
			t.Fatal("store SDK not initialized")
		}
	})

	t.Run("NewYCLockboxStoreWithServiceAccountKeyJSON", func(t *testing.T) {
		store, err := NewYCLockboxStoreWithServiceAccountKeyJSON(ctx, "b1g-folder", keyJSON)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		defer func() { _ = store.Close(ctx) }()
		if store.sdk == nil {
			t.Fatal("store SDK not initialized")
		}
	})

	t.Run("NewYCLockboxStoreWithInstanceServiceAccount", func(t *testing.T) {
		store, err := NewYCLockboxStoreWithInstanceServiceAccount(ctx, "b1g-folder")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		defer func() { _ = store.Close(ctx) }()
		if store.sdk == nil {
			t.Fatal("store SDK not initialized")
		}
	})

	t.Run("NewYCLockboxStore with options", func(t *testing.T) {
		store, err := NewYCLockboxStore(ctx, "b1g-folder",
			WithServiceAccountKey(key),
			WithEndpoint("127.0.0.1:8443", true),
		)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		defer func() { _ = store.Close(ctx) }()
		if store.sdk == nil {
			t.Fatal("store SDK not initialized")
		}
	})

	t.Run("NewYCLockboxStore with WithCredentials", func(t *testing.T) {
		store, err := NewYCLockboxStore(ctx, "b1g-folder",
			WithCredentials(ycsdk.NewIAMTokenCredentials("t1.custom")),
		)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		defer func() { _ = store.Close(ctx) }()
		if store.sdk == nil {
			t.Fatal("store SDK not initialized")
		}
	})

	t.Run("NewYCLockboxStoreFromSDK", func(t *testing.T) {
		sdk, err := ycsdk.Build(ctx, ycsdk.Config{
			Credentials: ycsdk.NewIAMTokenCredentials("t1.preconfigured"),
		})
		if err != nil {
			t.Fatalf("ycsdk.Build: %v", err)
		}
		store := NewYCLockboxStoreFromSDK(sdk, "b1g-folder")
		defer func() { _ = store.Close(ctx) }()
		if store.sdk != sdk || store.folderID != "b1g-folder" {
			t.Fatal("NewYCLockboxStoreFromSDK did not preserve sdk and folderID")
		}
	})

	t.Run("Receiver Authenticate* methods and re-authentication", func(t *testing.T) {
		store := &YCLockboxStore{folderID: "b1g-folder"}

		if err := store.AuthenticateWithIAMToken(ctx, "t1.first"); err != nil {
			t.Fatalf("AuthenticateWithIAMToken: %v", err)
		}
		firstSDK := store.sdk
		if firstSDK == nil {
			t.Fatal("expected initialized SDK")
		}

		if err := store.AuthenticateWithOAuthToken(ctx, "y0_second"); err != nil {
			t.Fatalf("AuthenticateWithOAuthToken: %v", err)
		}
		if store.sdk == nil || store.sdk == firstSDK {
			t.Fatal("expected new SDK instance after re-authentication")
		}

		if err := store.AuthenticateWithServiceAccountKeyFile(ctx, keyPath); err != nil {
			t.Fatalf("AuthenticateWithServiceAccountKeyFile: %v", err)
		}
		if err := store.AuthenticateWithServiceAccountKeyJSON(ctx, keyJSON); err != nil {
			t.Fatalf("AuthenticateWithServiceAccountKeyJSON: %v", err)
		}
		if err := store.AuthenticateWithInstanceServiceAccount(ctx); err != nil {
			t.Fatalf("AuthenticateWithInstanceServiceAccount: %v", err)
		}

		if err := store.Close(ctx); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if store.sdk != nil {
			t.Fatal("expected nil SDK after Close")
		}
	})
}

func TestYCLockboxStore_OptionValidationAndUninitializedGuards(t *testing.T) {
	ctx := context.Background()

	invalidOpts := []struct {
		name string
		opt  YCLockboxOption
	}{
		{"empty IAM token", WithIAMToken("   ")},
		{"empty OAuth token", WithOAuthToken("")},
		{"empty SA key file path", WithServiceAccountKeyFile(" ")},
		{"missing SA key file", WithServiceAccountKeyFile("/nonexistent/key.json")},
		{"empty SA key JSON", WithServiceAccountKeyJSON([]byte("  "))},
		{"malformed SA key JSON", WithServiceAccountKeyJSON([]byte("{bad"))},
		{"nil iamkey.Key", WithServiceAccountKey(nil)},
		{"invalid iamkey.Key", WithServiceAccountKey(&iamkey.Key{Id: "only-id"})},
		{"nil credentials", WithCredentials(nil)},
		{"empty endpoint", WithEndpoint("  ", false)},
	}

	for _, tc := range invalidOpts {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := NewYCLockboxStore(ctx, "b1g-folder", tc.opt); err == nil {
				t.Errorf("expected error for %s, got nil", tc.name)
			}
		})
	}

	// Nil and uninitialized store guards
	var nilStore *YCLockboxStore
	if err := nilStore.Authenticate(ctx); err == nil {
		t.Error("expected error calling Authenticate on nil YCLockboxStore")
	}
	if err := nilStore.Close(ctx); err != nil {
		t.Errorf("expected nil error calling Close on nil YCLockboxStore, got %v", err)
	}

	uninit := NewYCLockboxStoreFromSDK(nil, "b1g-folder")
	if _, err := uninit.Create(ctx, CreateParams{Provider: "yandex", EggName: "app", FolderID: "b1g-folder"}); err == nil || !strings.Contains(err.Error(), "not initialized") {
		t.Errorf("expected uninitialized SDK error from Create, got %v", err)
	}
	if _, err := uninit.List(ctx); err == nil || !strings.Contains(err.Error(), "not initialized") {
		t.Errorf("expected uninitialized SDK error from List, got %v", err)
	}
	if _, err := uninit.Verify(ctx, "sec-123"); err == nil || !strings.Contains(err.Error(), "not initialized") {
		t.Errorf("expected uninitialized SDK error from Verify, got %v", err)
	}

	// Direct YCLockboxStore.Create enforces Yandex Lockbox [-_0-9a-z]+ naming before any API call
	authStore, err := NewYCLockboxStoreWithIAMToken(ctx, "b1g-folder", "t1.iam-token")
	if err != nil {
		t.Fatalf("NewYCLockboxStoreWithIAMToken: %v", err)
	}
	defer func() { _ = authStore.Close(ctx) }()

	if _, err := authStore.Create(ctx, CreateParams{
		Provider: "yandex",
		EggName:  "MyUppercaseEgg",
		FolderID: "b1g-folder",
	}); err == nil || !strings.Contains(err.Error(), "[-_0-9a-z]+") {
		t.Errorf("expected YC Lockbox naming constraint error from Create, got %v", err)
	}

	// Direct YCLockboxStore.Create rejects empty payload entry values before any API call
	if _, err := authStore.Create(ctx, CreateParams{
		Provider: "yandex",
		EggName:  "valid-egg",
		FolderID: "b1g-folder",
		Entries:  map[string]string{"runner-token": ""},
	}); err == nil || !strings.Contains(err.Error(), "runner-token") {
		t.Errorf("expected empty runner-token error from Create, got %v", err)
	}
}
