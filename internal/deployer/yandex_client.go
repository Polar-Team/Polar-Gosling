package deployer

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	sqstypes "github.com/aws/aws-sdk-go-v2/service/sqs/types"
	"github.com/polar-gosling/gosling/internal/spinner"
	"github.com/yandex-cloud/go-genproto/yandex/cloud/access"
	"github.com/yandex-cloud/go-genproto/yandex/cloud/containerregistry/v1"
	"github.com/yandex-cloud/go-genproto/yandex/cloud/iam/v1"
	"github.com/yandex-cloud/go-genproto/yandex/cloud/iam/v1/awscompatibility"
	apigwpb "github.com/yandex-cloud/go-genproto/yandex/cloud/serverless/apigateway/v1"
	containerspb "github.com/yandex-cloud/go-genproto/yandex/cloud/serverless/containers/v1"
	triggerspb "github.com/yandex-cloud/go-genproto/yandex/cloud/serverless/triggers/v1"
	storagepb "github.com/yandex-cloud/go-genproto/yandex/cloud/storage/v1"
	ydbpb "github.com/yandex-cloud/go-genproto/yandex/cloud/ydb/v1"
	ycsdk "github.com/yandex-cloud/go-sdk"
	"github.com/yandex-cloud/go-sdk/iamkey"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// Compile-time interface check.
var _ CloudDeployer = (*YandexCloudClient)(nil)

// serviceAccountInfo holds the resolved cloud ID and the roles bound to a service account.
type serviceAccountInfo struct {
	Name  string
	ID    string
	Roles []string
}

// YandexCloudClient wraps the Yandex Cloud Go SDK for deploying backend infrastructure.
// Individual runner deployment is handled by MotherGoose using OpenTofu.
type YandexCloudClient struct {
	sdk         *ycsdk.SDK
	folderID    string
	cloudID     string
	httpClient  *http.Client
	ymqEndpoint string // overrides default YMQ endpoint (used in tests)
	stepRunner  func(msg string, fn func() error) error
	sleepFn     func(ctx context.Context, d time.Duration) error

	// Populated during deployment for cross-step references (reset on each run).
	serviceAccounts     []serviceAccountInfo // resolved SA entries (ID + bound roles)
	databaseEndpoint    string
	taskQueueURL        string
	registryID          string
	mgContainerID       string
	mgContainerURL      string
	apiGatewayURL       string
	tempAccessKeyID     string // temporary AWS-compatible key resource ID for cleanup
	tempAccessKeyKeyID  string // temporary AWS-compatible access_key_id
	tempAccessKeySecret string // temporary AWS-compatible secret_access_key
}

// NewYandexCloudClient creates a new Yandex Cloud client.
// Credentials are resolved from environment variables (YC_IAM_TOKEN / YC_TOKEN,
// YC_OAUTH_TOKEN, YC_SERVICE_ACCOUNT_KEY_FILE) with fallback to InstanceServiceAccount().
func NewYandexCloudClient(ctx context.Context, folderID, cloudID string) (*YandexCloudClient, error) {
	creds, err := resolveYCCredentials()
	if err != nil {
		return nil, fmt.Errorf("failed to resolve Yandex Cloud credentials: %w", err)
	}
	sdk, err := ycsdk.Build(ctx, ycsdk.Config{
		Credentials: creds,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create Yandex Cloud SDK: %w", err)
	}
	return &YandexCloudClient{
		sdk:        sdk,
		folderID:   folderID,
		cloudID:    cloudID,
		httpClient: &http.Client{Timeout: 30 * time.Second},
	}, nil
}

// resolveYCCredentials selects Yandex Cloud SDK credentials from standard environment
// variables, falling back to GCE/YC instance metadata service account authentication.
func resolveYCCredentials() (ycsdk.Credentials, error) {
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
	return ycsdk.InstanceServiceAccount(), nil
}

// FolderID returns the Yandex Cloud folder ID configured on this client.
func (c *YandexCloudClient) FolderID() string {
	return c.folderID
}

// CloudID returns the Yandex Cloud ID configured on this client.
func (c *YandexCloudClient) CloudID() string {
	return c.cloudID
}

// MGContainerURL returns the invoke URL of the deployed MotherGoose serverless container.
func (c *YandexCloudClient) MGContainerURL() string {
	return c.mgContainerURL
}

// APIGatewayURL returns the HTTPS endpoint of the deployed API Gateway after bootstrap.
func (c *YandexCloudClient) APIGatewayURL() string {
	return c.apiGatewayURL
}

func (c *YandexCloudClient) resetRunState() {
	c.serviceAccounts = nil
	c.databaseEndpoint = ""
	c.taskQueueURL = ""
	c.registryID = ""
	c.mgContainerID = ""
	c.mgContainerURL = ""
	c.apiGatewayURL = ""
	c.tempAccessKeyID = ""
	c.tempAccessKeyKeyID = ""
	c.tempAccessKeySecret = ""
}

// DeployBackendInfrastructure deploys all bootstrap infrastructure using the parsed MG/UF configs.
func (c *YandexCloudClient) DeployBackendInfrastructure(ctx context.Context, mgCfg *MGConfig, ufCfg *UFConfig) error {
	if mgCfg == nil {
		return fmt.Errorf("mothergoose config must not be nil")
	}
	c.resetRunState()
	defer c.cleanupTempAccessKey(ctx)

	steps := []struct {
		msg string
		fn  func(context.Context, *MGConfig, *UFConfig) error
	}{
		{"Creating service accounts", c.stepServiceAccounts},
		{"Creating YDB serverless database", c.stepYDBDatabase},
		{"Creating storage buckets", c.stepStorageBuckets},
		{"Creating message queues", c.stepMessageQueues},
		{"Creating container registry and pushing images", c.stepContainerRegistry},
		{"Deploying MotherGoose containers", c.stepMGContainers},
		{"Deploying UglyFox containers", c.stepUFContainers},
		{"Creating API Gateway", c.stepAPIGateway},
		{"Creating timer triggers", c.stepTimerTriggers},
		{"Triggering initial Git sync", c.stepInitialSync},
	}
	runStep := c.stepRunner
	if runStep == nil {
		runStep = spinner.Run
	}
	for _, s := range steps {
		if err := runStep(s.msg, func() error {
			return s.fn(ctx, mgCfg, ufCfg)
		}); err != nil {
			return err
		}
	}
	return nil
}

// saIDByName returns the cloud ID for the service account with the given name,
// or an empty string if not found.
func (c *YandexCloudClient) saIDByName(name string) string {
	for _, sa := range c.serviceAccounts {
		if sa.Name == name {
			return sa.ID
		}
	}
	return ""
}

// GetStatus retrieves the status of a Yandex Cloud backend infrastructure resource.
// resourceID accepts typed prefixes ("container:<name-or-id>", "apigateway:<name-or-id>",
// "ydb:<name-or-id>", "s3:<bucket>", "ymq:<queue>", "trigger:<name-or-id>",
// "registry:<name-or-id>", "sa:<name-or-id>") or bare resource names/IDs.
func (c *YandexCloudClient) GetStatus(ctx context.Context, resourceID string) (string, error) {
	resourceID = strings.TrimSpace(resourceID)
	if resourceID == "" {
		return "", fmt.Errorf("resourceID must not be empty")
	}
	if c.sdk == nil {
		return "", fmt.Errorf("Yandex Cloud SDK is not initialized")
	}

	if idx := strings.IndexByte(resourceID, ':'); idx > 0 {
		kind := strings.ToLower(resourceID[:idx])
		target := resourceID[idx+1:]
		if target == "" {
			return "", fmt.Errorf("missing resource identifier after %q prefix", kind+":")
		}
		return c.statusByKind(ctx, kind, target)
	}

	// Probe common YC backend resource types by name or ID.
	if status, err := c.containerStatus(ctx, resourceID); err == nil {
		return status, nil
	}
	if status, err := c.apiGatewayStatus(ctx, resourceID); err == nil {
		return status, nil
	}
	if status, err := c.ydbStatus(ctx, resourceID); err == nil {
		return status, nil
	}
	if status, err := c.triggerStatus(ctx, resourceID); err == nil {
		return status, nil
	}
	if status, err := c.registryStatus(ctx, resourceID); err == nil {
		return status, nil
	}
	if status, err := c.bucketStatus(ctx, resourceID); err == nil {
		return status, nil
	}

	return "", fmt.Errorf("Yandex Cloud resource %q not found in folder %s", resourceID, c.folderID)
}

func (c *YandexCloudClient) statusByKind(ctx context.Context, kind, target string) (string, error) {
	switch kind {
	case "container":
		return c.containerStatus(ctx, target)
	case "apigateway", "apigw":
		return c.apiGatewayStatus(ctx, target)
	case "ydb", "database", "db":
		return c.ydbStatus(ctx, target)
	case "s3", "bucket", "storage":
		return c.bucketStatus(ctx, target)
	case "ymq", "sqs", "queue":
		return c.ymqStatus(ctx, target)
	case "trigger":
		return c.triggerStatus(ctx, target)
	case "registry", "cr":
		return c.registryStatus(ctx, target)
	case "sa", "service_account":
		return c.serviceAccountStatus(ctx, target)
	default:
		return "", fmt.Errorf("unsupported Yandex Cloud resource kind %q", kind)
	}
}

func (c *YandexCloudClient) containerStatus(ctx context.Context, nameOrID string) (string, error) {
	list, err := c.sdk.Serverless().Containers().Container().List(ctx, &containerspb.ListContainersRequest{
		FolderId: c.folderID,
	})
	if err != nil {
		return "", err
	}
	for _, ct := range list.Containers {
		if ct.Name == nameOrID || ct.Id == nameOrID {
			return ct.Status.String(), nil
		}
	}
	ct, err := c.sdk.Serverless().Containers().Container().Get(ctx, &containerspb.GetContainerRequest{
		ContainerId: nameOrID,
	})
	if err != nil {
		return "", err
	}
	return ct.Status.String(), nil
}

func (c *YandexCloudClient) apiGatewayStatus(ctx context.Context, nameOrID string) (string, error) {
	list, err := c.sdk.Serverless().APIGateway().ApiGateway().List(ctx, &apigwpb.ListApiGatewayRequest{
		FolderId: c.folderID,
	})
	if err != nil {
		return "", err
	}
	for _, gw := range list.ApiGateways {
		if gw.Name == nameOrID || gw.Id == nameOrID {
			return gw.Status.String(), nil
		}
	}
	gw, err := c.sdk.Serverless().APIGateway().ApiGateway().Get(ctx, &apigwpb.GetApiGatewayRequest{
		ApiGatewayId: nameOrID,
	})
	if err != nil {
		return "", err
	}
	return gw.Status.String(), nil
}

func (c *YandexCloudClient) ydbStatus(ctx context.Context, nameOrID string) (string, error) {
	list, err := c.sdk.YDB().Database().List(ctx, &ydbpb.ListDatabasesRequest{
		FolderId: c.folderID,
	})
	if err != nil {
		return "", err
	}
	for _, db := range list.Databases {
		if db.Name == nameOrID || db.Id == nameOrID {
			return db.Status.String(), nil
		}
	}
	db, err := c.sdk.YDB().Database().Get(ctx, &ydbpb.GetDatabaseRequest{
		DatabaseId: nameOrID,
	})
	if err != nil {
		return "", err
	}
	return db.Status.String(), nil
}

func (c *YandexCloudClient) bucketStatus(ctx context.Context, bucketName string) (string, error) {
	list, err := c.sdk.StorageAPI().Bucket().List(ctx, &storagepb.ListBucketsRequest{
		FolderId: c.folderID,
	})
	if err != nil {
		return "", err
	}
	for _, b := range list.Buckets {
		if b.Name == bucketName {
			return "ACTIVE", nil
		}
	}
	return "", fmt.Errorf("bucket %q not found", bucketName)
}

func (c *YandexCloudClient) ymqStatus(ctx context.Context, queueName string) (string, error) {
	standalone := len(c.serviceAccounts) == 0 && c.tempAccessKeyID == ""
	if standalone {
		defer c.cleanupTempAccessKey(ctx)
	}
	sqsc, err := c.newSQSClient(ctx)
	if err != nil {
		return "", err
	}
	out, err := doYMQWithRetry(ctx, c, func() (*sqs.GetQueueUrlOutput, error) {
		return sqsc.GetQueueUrl(ctx, &sqs.GetQueueUrlInput{QueueName: aws.String(queueName)})
	})
	if err != nil || out.QueueUrl == nil {
		return "", fmt.Errorf("YMQ queue %q not found: %w", queueName, err)
	}
	return "ACTIVE", nil
}

func (c *YandexCloudClient) triggerStatus(ctx context.Context, nameOrID string) (string, error) {
	list, err := c.sdk.Serverless().Triggers().Trigger().List(ctx, &triggerspb.ListTriggersRequest{
		FolderId: c.folderID,
	})
	if err != nil {
		return "", err
	}
	for _, t := range list.Triggers {
		if t.Name == nameOrID || t.Id == nameOrID {
			return t.Status.String(), nil
		}
	}
	t, err := c.sdk.Serverless().Triggers().Trigger().Get(ctx, &triggerspb.GetTriggerRequest{
		TriggerId: nameOrID,
	})
	if err != nil {
		return "", err
	}
	return t.Status.String(), nil
}

func (c *YandexCloudClient) registryStatus(ctx context.Context, nameOrID string) (string, error) {
	list, err := c.sdk.ContainerRegistry().Registry().List(ctx, &containerregistry.ListRegistriesRequest{
		FolderId: c.folderID,
	})
	if err != nil {
		return "", err
	}
	for _, r := range list.Registries {
		if r.Name == nameOrID || r.Id == nameOrID {
			return r.Status.String(), nil
		}
	}
	r, err := c.sdk.ContainerRegistry().Registry().Get(ctx, &containerregistry.GetRegistryRequest{
		RegistryId: nameOrID,
	})
	if err != nil {
		return "", err
	}
	return r.Status.String(), nil
}

func (c *YandexCloudClient) serviceAccountStatus(ctx context.Context, nameOrID string) (string, error) {
	list, err := c.sdk.IAM().ServiceAccount().List(ctx, &iam.ListServiceAccountsRequest{
		FolderId: c.folderID,
	})
	if err != nil {
		return "", err
	}
	prefix := nameOrID + "-"
	for _, sa := range list.ServiceAccounts {
		if sa.Id == nameOrID || sa.Name == nameOrID || strings.HasPrefix(sa.Name, prefix) {
			return "ACTIVE", nil
		}
	}
	return "", fmt.Errorf("service account %q not found", nameOrID)
}

// ---------------------------------------------------------------------------
// 40.1 — Service account creation
// ---------------------------------------------------------------------------

func (c *YandexCloudClient) stepServiceAccounts(ctx context.Context, mgCfg *MGConfig, ufCfg *UFConfig) error {
	accounts := append([]ServiceAccountConfig{}, mgCfg.ServiceAccounts...)
	if ufCfg != nil && ufCfg.ServiceAccount.Name != "" {
		accounts = append(accounts, ufCfg.ServiceAccount)
	}
	for _, sa := range accounts {
		id, err := c.ensureServiceAccount(ctx, sa)
		if err != nil {
			return fmt.Errorf("service account %q: %w", sa.Name, err)
		}
		if err := c.ensureRoleBindings(ctx, id, sa.Roles); err != nil {
			return fmt.Errorf("roles for %q: %w", sa.Name, err)
		}
		c.serviceAccounts = append(c.serviceAccounts, serviceAccountInfo{
			Name:  sa.Name,
			ID:    id,
			Roles: sa.Roles,
		})
	}
	return nil
}

func (c *YandexCloudClient) ensureServiceAccount(ctx context.Context, sa ServiceAccountConfig) (string, error) {
	// List all SAs matching exact name or config name prefix (e.g. "mg-sa" or "mg-sa-a1b2c").
	var allSAs []*iam.ServiceAccount
	pageToken := ""
	for {
		resp, err := c.sdk.IAM().ServiceAccount().List(ctx, &iam.ListServiceAccountsRequest{
			FolderId:  c.folderID,
			PageSize:  1000,
			PageToken: pageToken,
		})
		if err != nil {
			return "", fmt.Errorf("list: %w", err)
		}
		allSAs = append(allSAs, resp.ServiceAccounts...)
		if resp.NextPageToken == "" {
			break
		}
		pageToken = resp.NextPageToken
	}

	prefix := sa.Name + "-"
	var matches []*iam.ServiceAccount
	for _, existing := range allSAs {
		if existing.Name == sa.Name || strings.HasPrefix(existing.Name, prefix) {
			matches = append(matches, existing)
		}
	}

	switch len(matches) {
	case 0:
		// None found — create a new one with a 5-char random postfix
		postfix, err := randomHex(5)
		if err != nil {
			return "", fmt.Errorf("generate postfix: %w", err)
		}
		fullName := prefix + postfix
		op, err := c.sdk.WrapOperation(c.sdk.IAM().ServiceAccount().Create(ctx, &iam.CreateServiceAccountRequest{
			FolderId:    c.folderID,
			Name:        fullName,
			Description: sa.Description,
		}))
		if err != nil {
			return "", fmt.Errorf("create: %w", err)
		}
		if err := op.Wait(ctx); err != nil {
			return "", fmt.Errorf("wait: %w", err)
		}
		res, err := op.Response()
		if err != nil {
			return "", fmt.Errorf("response: %w", err)
		}
		return res.(*iam.ServiceAccount).Id, nil

	case 1:
		// Exactly one match — reuse it
		return matches[0].Id, nil

	default:
		// Multiple matches — ask the user to pick one
		return promptUserPickSA(sa.Name, matches)
	}
}

// randomHex returns n random hex characters (n bytes → 2n hex chars, truncated to n).
func randomHex(n int) (string, error) {
	b := make([]byte, (n+1)/2)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b)[:n], nil
}

// promptUserPickSA prints the duplicate SA list and asks the user to choose one interactively.
func promptUserPickSA(configName string, matches []*iam.ServiceAccount) (string, error) {
	fmt.Fprintf(os.Stderr, "\nMultiple service accounts found with prefix %q:\n", configName+"-")
	for i, sa := range matches {
		fmt.Fprintf(os.Stderr, "  [%d] %s  (id: %s)\n", i+1, sa.Name, sa.Id)
	}
	fmt.Fprintf(os.Stderr, "Enter number to use: ")

	scanner := bufio.NewScanner(os.Stdin)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		var choice int
		if _, err := fmt.Sscanf(line, "%d", &choice); err != nil || choice < 1 || choice > len(matches) {
			fmt.Fprintf(os.Stderr, "Invalid choice, enter 1-%d: ", len(matches))
			continue
		}
		return matches[choice-1].Id, nil
	}
	return "", fmt.Errorf("no selection made for service account %q", configName)
}

func (c *YandexCloudClient) ensureRoleBindings(ctx context.Context, saID string, roles []string) error {
	if len(roles) == 0 {
		return nil
	}

	// Query existing folder access bindings so re-runs do not emit duplicate ADD deltas.
	existingRoles := make(map[string]bool)
	pageToken := ""
	for {
		resp, err := c.sdk.ResourceManager().Folder().ListAccessBindings(ctx, &access.ListAccessBindingsRequest{
			ResourceId: c.folderID,
			PageSize:   1000,
			PageToken:  pageToken,
		})
		if err != nil {
			return fmt.Errorf("list access bindings: %w", err)
		}
		for _, b := range resp.AccessBindings {
			if b.Subject != nil && b.Subject.Id == saID && b.Subject.Type == "serviceAccount" {
				existingRoles[b.RoleId] = true
			}
		}
		if resp.NextPageToken == "" {
			break
		}
		pageToken = resp.NextPageToken
	}

	deltas := make([]*access.AccessBindingDelta, 0, len(roles))
	for _, role := range roles {
		if existingRoles[role] {
			continue
		}
		deltas = append(deltas, &access.AccessBindingDelta{
			Action: access.AccessBindingAction_ADD,
			AccessBinding: &access.AccessBinding{
				RoleId: role,
				Subject: &access.Subject{
					Id:   saID,
					Type: "serviceAccount",
				},
			},
		})
	}
	if len(deltas) == 0 {
		return nil
	}

	op, err := c.sdk.WrapOperation(c.sdk.ResourceManager().Folder().UpdateAccessBindings(ctx, &access.UpdateAccessBindingsRequest{
		ResourceId:          c.folderID,
		AccessBindingDeltas: deltas,
	}))
	if err != nil {
		return fmt.Errorf("update bindings: %w", err)
	}
	return op.Wait(ctx)
}

// ensureServiceAccountRole checks whether saID already holds requiredRole (or any
// superseding role such as "editor" or "admin") on c.folderID, and binds requiredRole
// if missing.
func (c *YandexCloudClient) ensureServiceAccountRole(ctx context.Context, saID, requiredRole string, supersedingRoles ...string) error {
	if saID == "" || requiredRole == "" || c.sdk == nil {
		return nil
	}

	existingRoles := make(map[string]bool)
	pageToken := ""
	for {
		resp, err := c.sdk.ResourceManager().Folder().ListAccessBindings(ctx, &access.ListAccessBindingsRequest{
			ResourceId: c.folderID,
			PageSize:   1000,
			PageToken:  pageToken,
		})
		if err != nil {
			return fmt.Errorf("list access bindings: %w", err)
		}
		for _, b := range resp.AccessBindings {
			if b.Subject != nil && b.Subject.Id == saID && b.Subject.Type == "serviceAccount" {
				existingRoles[b.RoleId] = true
			}
		}
		if resp.NextPageToken == "" {
			break
		}
		pageToken = resp.NextPageToken
	}

	if existingRoles[requiredRole] {
		return nil
	}
	for _, sup := range supersedingRoles {
		if existingRoles[sup] {
			return nil
		}
	}

	op, err := c.sdk.WrapOperation(c.sdk.ResourceManager().Folder().UpdateAccessBindings(ctx, &access.UpdateAccessBindingsRequest{
		ResourceId: c.folderID,
		AccessBindingDeltas: []*access.AccessBindingDelta{
			{
				Action: access.AccessBindingAction_ADD,
				AccessBinding: &access.AccessBinding{
					RoleId: requiredRole,
					Subject: &access.Subject{
						Id:   saID,
						Type: "serviceAccount",
					},
				},
			},
		},
	}))
	if err != nil {
		return fmt.Errorf("bind role %q on folder %s: %w", requiredRole, c.folderID, err)
	}
	return op.Wait(ctx)
}

// ---------------------------------------------------------------------------
// 40.2 — YDB serverless database creation
// ---------------------------------------------------------------------------

func (c *YandexCloudClient) stepYDBDatabase(ctx context.Context, mgCfg *MGConfig, _ *UFConfig) error {
	if mgCfg.Database.Name == "" {
		return nil
	}
	// Idempotent: check if already exists
	list, err := c.sdk.YDB().Database().List(ctx, &ydbpb.ListDatabasesRequest{FolderId: c.folderID})
	if err != nil {
		return fmt.Errorf("list YDB databases: %w", err)
	}
	for _, db := range list.Databases {
		if db.Name == mgCfg.Database.Name {
			c.databaseEndpoint = db.Endpoint
			return nil
		}
	}

	op, err := c.sdk.WrapOperation(c.sdk.YDB().Database().Create(ctx, &ydbpb.CreateDatabaseRequest{
		FolderId: c.folderID,
		Name:     mgCfg.Database.Name,
		DatabaseType: &ydbpb.CreateDatabaseRequest_ServerlessDatabase{
			ServerlessDatabase: &ydbpb.ServerlessDatabase{},
		},
	}))
	if err != nil {
		return fmt.Errorf("create YDB: %w", err)
	}
	pollCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	if err := op.Wait(pollCtx); err != nil {
		return fmt.Errorf("wait YDB: %w", err)
	}
	res, err := op.Response()
	if err != nil {
		return fmt.Errorf("YDB response: %w", err)
	}
	c.databaseEndpoint = res.(*ydbpb.Database).Endpoint
	return nil
}

// ---------------------------------------------------------------------------
// 40.3 — Object Storage (S3-compatible) bucket creation
// ---------------------------------------------------------------------------

func (c *YandexCloudClient) stepStorageBuckets(ctx context.Context, mgCfg *MGConfig, _ *UFConfig) error {
	if mgCfg.Storage.BucketName == "" {
		return nil
	}

	// Prefer the native YC Storage gRPC management API: it uses IAM credentials directly
	// and binds the new bucket to c.folderID without requiring static AWS keys.
	list, err := c.sdk.StorageAPI().Bucket().List(ctx, &storagepb.ListBucketsRequest{
		FolderId: c.folderID,
	})
	if err != nil {
		return fmt.Errorf("list storage buckets: %w", err)
	}
	for _, b := range list.Buckets {
		if b.Name == mgCfg.Storage.BucketName {
			return nil
		}
	}

	op, err := c.sdk.WrapOperation(c.sdk.StorageAPI().Bucket().Create(ctx, &storagepb.CreateBucketRequest{
		FolderId: c.folderID,
		Name:     mgCfg.Storage.BucketName,
		AnonymousAccessFlags: &storagepb.AnonymousAccessFlags{
			Read:       wrapperspb.Bool(false),
			List:       wrapperspb.Bool(false),
			ConfigRead: wrapperspb.Bool(false),
		},
	}))
	if err != nil {
		return fmt.Errorf("create bucket %q: %w", mgCfg.Storage.BucketName, err)
	}
	if err := op.Wait(ctx); err != nil {
		return fmt.Errorf("wait bucket %q: %w", mgCfg.Storage.BucketName, err)
	}
	return nil
}

const defaultYMQEndpoint = "https://message-queue.api.cloud.yandex.net"

// isYandexStaticAccessKeyID reports whether ak looks like a Yandex Cloud static access
// key ID (which starts with "YC", e.g. "YCAJ...") rather than an Amazon AWS key ("AKIA"/"ASIA").
func isYandexStaticAccessKeyID(ak string) bool {
	return strings.HasPrefix(ak, "YC")
}

func saHasYMQAdminRole(roles []string) bool {
	for _, r := range roles {
		if r == "ymq.admin" || r == "editor" || r == "admin" {
			return true
		}
	}
	return false
}

// resolveAWSCompatCredentials resolves AWS SigV4 static credentials required by Yandex
// Cloud's YMQ (SQS-compatible) HTTP endpoint.
// It checks YC_ACCESS_KEY_ID / YC_SECRET_ACCESS_KEY, then AWS_ACCESS_KEY_ID / AWS_SECRET_ACCESS_KEY
// (only when the key ID has a Yandex Cloud "YC" prefix so Amazon AWS credentials in the shell
// do not collide), and otherwise ensures "ymq.admin" on a resolved service account and provisions
// a short-lived static access key (cleaned up automatically when DeployBackendInfrastructure exits).
func (c *YandexCloudClient) resolveAWSCompatCredentials(ctx context.Context) (string, string, error) {
	if ak, sk := strings.TrimSpace(os.Getenv("YC_ACCESS_KEY_ID")), strings.TrimSpace(os.Getenv("YC_SECRET_ACCESS_KEY")); ak != "" && sk != "" {
		return ak, sk, nil
	}
	if ak, sk := strings.TrimSpace(os.Getenv("AWS_ACCESS_KEY_ID")), strings.TrimSpace(os.Getenv("AWS_SECRET_ACCESS_KEY")); ak != "" && sk != "" && isYandexStaticAccessKeyID(ak) {
		return ak, sk, nil
	}
	if c.tempAccessKeyKeyID != "" && c.tempAccessKeySecret != "" {
		return c.tempAccessKeyKeyID, c.tempAccessKeySecret, nil
	}

	var targetSAID string
	// Prefer a service account already configured with ymq.admin / editor / admin.
	for _, sa := range c.serviceAccounts {
		if sa.ID != "" && saHasYMQAdminRole(sa.Roles) {
			targetSAID = sa.ID
			break
		}
	}
	if targetSAID == "" {
		for _, sa := range c.serviceAccounts {
			if sa.ID != "" {
				targetSAID = sa.ID
				break
			}
		}
	}
	// Fallback for standalone calls (e.g., GetStatus("ymq:...")) where c.serviceAccounts wasn't populated.
	if targetSAID == "" && c.sdk != nil && c.folderID != "" {
		if list, err := c.sdk.IAM().ServiceAccount().List(ctx, &iam.ListServiceAccountsRequest{
			FolderId: c.folderID,
			PageSize: 100,
		}); err == nil {
			for _, sa := range list.ServiceAccounts {
				if sa.Id != "" {
					targetSAID = sa.Id
					break
				}
			}
		}
	}
	if targetSAID == "" {
		return "", "", fmt.Errorf(
			"YMQ requires AWS-compatible static credentials: set YC_ACCESS_KEY_ID and YC_SECRET_ACCESS_KEY or define a service_account block in MG/config.fly",
		)
	}

	// Ensure the service account used to sign YMQ requests has ymq.admin on the folder;
	// without ymq.admin (or editor/admin), YMQ rejects CreateQueue with AccessDeniedException.
	if err := c.ensureServiceAccountRole(ctx, targetSAID, "ymq.admin", "editor", "admin"); err != nil {
		return "", "", fmt.Errorf("ensure ymq.admin role for SA %q: %w", targetSAID, err)
	}

	keyResp, err := c.sdk.IAM().AWSCompatibility().AccessKey().Create(ctx, &awscompatibility.CreateAccessKeyRequest{
		ServiceAccountId: targetSAID,
		Description:      "polar-gosling temporary bootstrap access key",
	})
	if err != nil {
		return "", "", fmt.Errorf("create temporary static access key for SA %q: %w", targetSAID, err)
	}
	if keyResp.AccessKey == nil || keyResp.AccessKey.KeyId == "" || keyResp.Secret == "" {
		return "", "", fmt.Errorf("temporary static access key response was incomplete")
	}
	c.tempAccessKeyID = keyResp.AccessKey.Id
	c.tempAccessKeyKeyID = keyResp.AccessKey.KeyId
	c.tempAccessKeySecret = keyResp.Secret
	return keyResp.AccessKey.KeyId, keyResp.Secret, nil
}

func (c *YandexCloudClient) cleanupTempAccessKey(ctx context.Context) {
	if c.tempAccessKeyID == "" || c.sdk == nil {
		return
	}
	cleanupCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	op, err := c.sdk.WrapOperation(c.sdk.IAM().AWSCompatibility().AccessKey().Delete(cleanupCtx, &awscompatibility.DeleteAccessKeyRequest{
		AccessKeyId: c.tempAccessKeyID,
	}))
	if err == nil {
		_ = op.Wait(cleanupCtx)
	}
	c.tempAccessKeyID = ""
	c.tempAccessKeyKeyID = ""
	c.tempAccessKeySecret = ""
}

func (c *YandexCloudClient) sleep(ctx context.Context, d time.Duration) error {
	if c.sleepFn != nil {
		return c.sleepFn(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func isYMQQueueNotFoundError(err error) bool {
	if err == nil {
		return false
	}
	var qne *sqstypes.QueueDoesNotExist
	if errors.As(err, &qne) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "QueueDoesNotExist") ||
		strings.Contains(msg, "NonExistentQueue")
}

func isYMQAuthPropagationError(err error) bool {
	if err == nil || isYMQQueueNotFoundError(err) {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "AccessDenied") ||
		strings.Contains(msg, "IAM authorization error") ||
		strings.Contains(msg, "InvalidClientTokenId") ||
		strings.Contains(msg, "SignatureDoesNotMatch")
}

// doYMQWithRetry executes an SQS/YMQ operation and retries on transient IAM
// propagation errors (newly bound ymq.admin role or newly minted static access key).
func doYMQWithRetry[T any](ctx context.Context, c *YandexCloudClient, fn func() (T, error)) (T, error) {
	delays := []time.Duration{
		1 * time.Second,
		2 * time.Second,
		3 * time.Second,
		4 * time.Second,
		5 * time.Second,
		5 * time.Second,
		5 * time.Second,
	}
	var zero T
	res, err := fn()
	if err == nil || !isYMQAuthPropagationError(err) {
		return res, err
	}
	for _, d := range delays {
		if sleepErr := c.sleep(ctx, d); sleepErr != nil {
			return zero, err
		}
		res, err = fn()
		if err == nil || !isYMQAuthPropagationError(err) {
			return res, err
		}
	}
	return zero, fmt.Errorf(
		"%w (ensure the service account owning the static access key has the \"ymq.admin\" or \"editor\" role on folder %s)",
		err, c.folderID,
	)
}

// ---------------------------------------------------------------------------
// 40.4 — YMQ message queue creation
// ---------------------------------------------------------------------------

func (c *YandexCloudClient) stepMessageQueues(ctx context.Context, mgCfg *MGConfig, ufCfg *UFConfig) error {
	if mgCfg.Queues.DLQ.Name == "" && mgCfg.Queues.TaskQueue.Name == "" {
		return nil
	}

	// Ensure all runtime service accounts (MotherGoose and UglyFox) also hold ymq.admin
	// so Celery workers can consume and publish tasks once deployed.
	for _, sa := range c.serviceAccounts {
		if sa.ID != "" {
			if err := c.ensureServiceAccountRole(ctx, sa.ID, "ymq.admin", "editor", "admin"); err != nil {
				return fmt.Errorf("ensure ymq.admin role for SA %q: %w", sa.Name, err)
			}
		}
	}

	sqsc, err := c.newSQSClient(ctx)
	if err != nil {
		return err
	}

	// Create DLQ first and fetch its QueueArn so TaskQueue RedrivePolicy gets a valid ARN.
	dlqARN := ""
	if mgCfg.Queues.DLQ.Name != "" {
		_, dlqARN, err = c.ensureQueue(ctx, sqsc, mgCfg.Queues.DLQ, "")
		if err != nil {
			return fmt.Errorf("dlq: %w", err)
		}
	}
	if mgCfg.Queues.TaskQueue.Name != "" {
		queueURL, _, err := c.ensureQueue(ctx, sqsc, mgCfg.Queues.TaskQueue, dlqARN)
		if err != nil {
			return fmt.Errorf("task queue: %w", err)
		}
		c.taskQueueURL = queueURL
	}
	return nil
}

func (c *YandexCloudClient) ensureQueue(ctx context.Context, client *sqs.Client, mq QueueConfig, dlqARN string) (string, string, error) {
	var queueURL string
	existing, err := doYMQWithRetry(ctx, c, func() (*sqs.GetQueueUrlOutput, error) {
		return client.GetQueueUrl(ctx, &sqs.GetQueueUrlInput{QueueName: aws.String(mq.Name)})
	})
	if err == nil && existing.QueueUrl != nil {
		queueURL = *existing.QueueUrl
		if dlqARN != "" {
			redrive := fmt.Sprintf(`{"deadLetterTargetArn":"%s","maxReceiveCount":5}`, dlqARN)
			_, err := doYMQWithRetry(ctx, c, func() (*sqs.SetQueueAttributesOutput, error) {
				return client.SetQueueAttributes(ctx, &sqs.SetQueueAttributesInput{
					QueueUrl:   aws.String(queueURL),
					Attributes: map[string]string{"RedrivePolicy": redrive},
				})
			})
			if err != nil {
				return "", "", fmt.Errorf("set redrive policy on queue %q: %w", mq.Name, err)
			}
		}
	} else if err != nil && !isYMQQueueNotFoundError(err) {
		return "", "", fmt.Errorf("check existing queue %q: %w", mq.Name, err)
	} else {
		attrs := map[string]string{}
		if mq.VisibilityTimeout > 0 {
			attrs["VisibilityTimeout"] = fmt.Sprintf("%d", mq.VisibilityTimeout)
		}
		if mq.MessageRetention > 0 {
			attrs["MessageRetentionPeriod"] = fmt.Sprintf("%d", mq.MessageRetention)
		}
		if mq.MaxMessageSize > 0 {
			attrs["MaximumMessageSize"] = fmt.Sprintf("%d", mq.MaxMessageSize)
		}
		if mq.ReceiveWaitTime > 0 {
			attrs["ReceiveMessageWaitTimeSeconds"] = fmt.Sprintf("%d", mq.ReceiveWaitTime)
		}
		if dlqARN != "" {
			attrs["RedrivePolicy"] = fmt.Sprintf(`{"deadLetterTargetArn":"%s","maxReceiveCount":5}`, dlqARN)
		}
		out, err := doYMQWithRetry(ctx, c, func() (*sqs.CreateQueueOutput, error) {
			return client.CreateQueue(ctx, &sqs.CreateQueueInput{
				QueueName:  aws.String(mq.Name),
				Attributes: attrs,
			})
		})
		if err != nil {
			return "", "", fmt.Errorf("create queue %q: %w", mq.Name, err)
		}
		queueURL = aws.ToString(out.QueueUrl)
	}

	attrOut, err := doYMQWithRetry(ctx, c, func() (*sqs.GetQueueAttributesOutput, error) {
		return client.GetQueueAttributes(ctx, &sqs.GetQueueAttributesInput{
			QueueUrl:       aws.String(queueURL),
			AttributeNames: []sqstypes.QueueAttributeName{sqstypes.QueueAttributeNameQueueArn},
		})
	})
	if err != nil {
		return queueURL, "", fmt.Errorf("get queue ARN for %q: %w", mq.Name, err)
	}
	queueARN := attrOut.Attributes[string(sqstypes.QueueAttributeNameQueueArn)]
	return queueURL, queueARN, nil
}

func (c *YandexCloudClient) newSQSClient(ctx context.Context) (*sqs.Client, error) {
	accessKey, secretKey, err := c.resolveAWSCompatCredentials(ctx)
	if err != nil {
		return nil, fmt.Errorf("AWS-compatible credentials for YMQ: %w", err)
	}
	endpoint := c.ymqEndpoint
	if endpoint == "" {
		endpoint = defaultYMQEndpoint
	}
	opts := sqs.Options{
		Region:       "ru-central1",
		BaseEndpoint: aws.String(endpoint),
		Credentials:  credentials.NewStaticCredentialsProvider(accessKey, secretKey, ""),
	}
	if c.httpClient != nil {
		opts.HTTPClient = c.httpClient
	}
	return sqs.New(opts), nil
}

// ---------------------------------------------------------------------------
// 40.5 — Container Registry creation and image push
// ---------------------------------------------------------------------------

func (c *YandexCloudClient) stepContainerRegistry(ctx context.Context, mgCfg *MGConfig, ufCfg *UFConfig) error {
	registryName := mgCfg.Name

	list, err := c.sdk.ContainerRegistry().Registry().List(ctx, &containerregistry.ListRegistriesRequest{
		FolderId: c.folderID,
	})
	if err != nil {
		return fmt.Errorf("list registries: %w", err)
	}
	for _, r := range list.Registries {
		if r.Name == registryName {
			c.registryID = r.Id
			return c.pushImages(ctx, mgCfg, ufCfg)
		}
	}

	op, err := c.sdk.WrapOperation(c.sdk.ContainerRegistry().Registry().Create(ctx, &containerregistry.CreateRegistryRequest{
		FolderId: c.folderID,
		Name:     registryName,
	}))
	if err != nil {
		return fmt.Errorf("create registry: %w", err)
	}
	if err := op.Wait(ctx); err != nil {
		return fmt.Errorf("wait registry: %w", err)
	}
	res, err := op.Response()
	if err != nil {
		return fmt.Errorf("registry response: %w", err)
	}
	c.registryID = res.(*containerregistry.Registry).Id
	return c.pushImages(ctx, mgCfg, ufCfg)
}

func (c *YandexCloudClient) pushImages(ctx context.Context, mgCfg *MGConfig, ufCfg *UFConfig) error {
	version := mgCfg.ImageVersion
	if version == "" {
		version = "latest"
	}

	mgSource := fmt.Sprintf("%s:%s", GHCRMotherGooseImage, version)
	ufSource := fmt.Sprintf("%s:%s", GHCRUglyFoxImage, version)
	mgTarget := fmt.Sprintf("cr.yandex/%s/mothergoose:%s", c.registryID, version)
	ufTarget := fmt.Sprintf("cr.yandex/%s/uglyfox:%s", c.registryID, version)

	if err := dockerPullTagPush(ctx, mgSource, mgTarget); err != nil {
		return fmt.Errorf("mothergoose image: %w", err)
	}
	if err := dockerPullTagPush(ctx, ufSource, ufTarget); err != nil {
		return fmt.Errorf("uglyfox image: %w", err)
	}

	if mgCfg.FastAPIApp.Image == "" || strings.HasPrefix(mgCfg.FastAPIApp.Image, GHCRMotherGooseImage) {
		mgCfg.FastAPIApp.Image = mgTarget
	}
	// CeleryWorkers inherits image from FastAPIApp — no separate image field
	if ufCfg != nil && (ufCfg.Workers.Image == "" || strings.HasPrefix(ufCfg.Workers.Image, GHCRUglyFoxImage)) {
		ufCfg.Workers.Image = ufTarget
	}
	return nil
}

// dockerPullTagPush pulls a source image, re-tags it, and pushes to the target registry.
func dockerPullTagPush(ctx context.Context, source, target string) error {
	pull := exec.CommandContext(ctx, "docker", "pull", source)
	if out, err := pull.CombinedOutput(); err != nil {
		return fmt.Errorf("docker pull %s: %s: %w", source, string(out), err)
	}
	tag := exec.CommandContext(ctx, "docker", "tag", source, target)
	if out, err := tag.CombinedOutput(); err != nil {
		return fmt.Errorf("docker tag %s → %s: %s: %w", source, target, string(out), err)
	}
	push := exec.CommandContext(ctx, "docker", "push", target)
	if out, err := push.CombinedOutput(); err != nil {
		return fmt.Errorf("docker push %s: %s: %w", target, string(out), err)
	}
	return nil
}

// ---------------------------------------------------------------------------
// 40.6 — MotherGoose serverless container deployment
// ---------------------------------------------------------------------------

func (c *YandexCloudClient) stepMGContainers(ctx context.Context, mgCfg *MGConfig, _ *UFConfig) error {
	fastAPICfg := mgCfg.FastAPIApp
	fastAPICfg.Environment = c.buildMGEnvironment(mgCfg, mgCfg.FastAPIApp.Environment)

	id, url, err := c.deployContainer(ctx, fastAPICfg)
	if err != nil {
		return fmt.Errorf("fastapi container: %w", err)
	}
	c.mgContainerID = id
	c.mgContainerURL = url

	// Celery workers share the same image, name prefix, and SA as FastAPIApp
	celeryContainer := ServerlessContainerConfig{
		Name:             mgCfg.FastAPIApp.Name + "-celery",
		Image:            mgCfg.FastAPIApp.Image,
		ServiceAccount:   mgCfg.FastAPIApp.ServiceAccount,
		Memory:           mgCfg.CeleryWorkers.Memory,
		Cores:            mgCfg.CeleryWorkers.Cores,
		CoreFraction:     mgCfg.CeleryWorkers.CoreFraction,
		ExecutionTimeout: mgCfg.CeleryWorkers.ExecutionTimeout,
		Concurrency:      mgCfg.CeleryWorkers.Concurrency,
		Environment:      fastAPICfg.Environment,
	}
	if celeryContainer.Memory == 0 {
		celeryContainer.Memory = mgCfg.FastAPIApp.Memory
	}
	if _, _, err := c.deployContainer(ctx, celeryContainer); err != nil {
		return fmt.Errorf("celery container: %w", err)
	}
	return nil
}

// ---------------------------------------------------------------------------
// 40.7 — UglyFox serverless container deployment
// ---------------------------------------------------------------------------

func (c *YandexCloudClient) stepUFContainers(ctx context.Context, mgCfg *MGConfig, ufCfg *UFConfig) error {
	if ufCfg == nil || ufCfg.Workers.Name == "" {
		return nil
	}
	workerCfg := ufCfg.Workers
	if workerCfg.ServiceAccount == "" && ufCfg.ServiceAccount.Name != "" {
		workerCfg.ServiceAccount = ufCfg.ServiceAccount.Name
	}
	workerCfg.Environment = c.buildUFEnvironment(mgCfg, ufCfg.Workers.Environment)

	if _, _, err := c.deployContainer(ctx, workerCfg); err != nil {
		return fmt.Errorf("uglyfox container: %w", err)
	}
	return nil
}

func (c *YandexCloudClient) buildMGEnvironment(mgCfg *MGConfig, userEnv map[string]string) map[string]string {
	defaults := map[string]string{
		"MOTHERGOOSE_DB_BACKEND": "ydb",
	}
	if c.databaseEndpoint != "" {
		defaults["MOTHERGOOSE_YDB_ENDPOINT"] = c.databaseEndpoint
	}
	if mgCfg != nil && mgCfg.Storage.BucketName != "" {
		defaults["MOTHERGOOSE_S3_BUCKET"] = mgCfg.Storage.BucketName
		defaults["MOTHERGOOSE_S3_ENDPOINT_URL"] = "https://storage.yandexcloud.net"
	}
	if c.taskQueueURL != "" {
		defaults["MOTHERGOOSE_CELERY_BROKER_URL"] = c.taskQueueURL
	}
	if c.folderID != "" {
		defaults["MOTHERGOOSE_YC_FOLDER_ID"] = c.folderID
	}
	return mergeEnvWithDefaults(userEnv, defaults)
}

func (c *YandexCloudClient) buildUFEnvironment(mgCfg *MGConfig, userEnv map[string]string) map[string]string {
	defaults := map[string]string{
		"UGLYFOX_DB_BACKEND": "ydb",
	}
	if c.databaseEndpoint != "" {
		defaults["UGLYFOX_YDB_ENDPOINT"] = c.databaseEndpoint
	}
	if c.taskQueueURL != "" {
		defaults["UGLYFOX_CELERY_BROKER_URL"] = c.taskQueueURL
	}
	if mgCfg != nil && mgCfg.Queues.TaskQueue.Name != "" {
		defaults["UGLYFOX_MOTHERGOOSE_QUEUE"] = mgCfg.Queues.TaskQueue.Name
	}
	if c.folderID != "" {
		defaults["UGLYFOX_YC_FOLDER_ID"] = c.folderID
	}
	return mergeEnvWithDefaults(userEnv, defaults)
}

// deployContainer creates (or finds) a serverless container and deploys a new revision.
// Returns (containerID, invokeURL, error).
func (c *YandexCloudClient) deployContainer(ctx context.Context, cfg ServerlessContainerConfig) (string, string, error) {
	if cfg.Name == "" {
		return "", "", nil
	}

	// Ensure container exists
	containerID, err := c.ensureContainer(ctx, cfg.Name)
	if err != nil {
		return "", "", err
	}

	// Build revision request
	mem := int64(cfg.Memory) * 1024 * 1024
	if mem == 0 {
		mem = 128 * 1024 * 1024
	}
	req := &containerspb.DeployContainerRevisionRequest{
		ContainerId: containerID,
		Resources: &containerspb.Resources{
			Memory: mem,
		},
		ImageSpec: &containerspb.ImageSpec{
			ImageUrl:    cfg.Image,
			Environment: cfg.Environment,
		},
	}
	if cfg.Cores > 0 {
		req.Resources.Cores = int64(cfg.Cores)
	}
	if cfg.CoreFraction > 0 {
		req.Resources.CoreFraction = int64(cfg.CoreFraction)
	}
	if saID := c.saIDByName(cfg.ServiceAccount); saID != "" {
		req.ServiceAccountId = saID
		if strings.HasPrefix(cfg.Image, "cr.yandex/") {
			if err := c.ensureServiceAccountRole(ctx, saID, "container-registry.images.puller", "container-registry.admin", "editor", "admin"); err != nil {
				return "", "", fmt.Errorf("ensure container-registry.images.puller role for %q: %w", cfg.ServiceAccount, err)
			}
		}
	}
	if cfg.Concurrency > 0 {
		req.Concurrency = int64(cfg.Concurrency)
	}
	if cfg.ExecutionTimeout != "" {
		if d, err := time.ParseDuration(cfg.ExecutionTimeout); err == nil {
			req.ExecutionTimeout = durationpb.New(d)
		}
	}

	op, err := c.sdk.WrapOperation(c.sdk.Serverless().Containers().Container().DeployRevision(ctx, req))
	if err != nil {
		return "", "", fmt.Errorf("deploy revision %q: %w", cfg.Name, err)
	}
	if err := op.Wait(ctx); err != nil {
		return "", "", fmt.Errorf("wait revision %q: %w", cfg.Name, err)
	}

	// Fetch container URL
	ct, err := c.sdk.Serverless().Containers().Container().Get(ctx, &containerspb.GetContainerRequest{
		ContainerId: containerID,
	})
	if err != nil {
		return containerID, "", fmt.Errorf("get container %q: %w", cfg.Name, err)
	}
	return containerID, ct.Url, nil
}

func (c *YandexCloudClient) ensureContainer(ctx context.Context, name string) (string, error) {
	list, err := c.sdk.Serverless().Containers().Container().List(ctx, &containerspb.ListContainersRequest{
		FolderId: c.folderID,
	})
	if err != nil {
		return "", fmt.Errorf("list containers: %w", err)
	}
	for _, ct := range list.Containers {
		if ct.Name == name {
			return ct.Id, nil
		}
	}

	op, err := c.sdk.WrapOperation(c.sdk.Serverless().Containers().Container().Create(ctx, &containerspb.CreateContainerRequest{
		FolderId: c.folderID,
		Name:     name,
	}))
	if err != nil {
		return "", fmt.Errorf("create container %q: %w", name, err)
	}
	if err := op.Wait(ctx); err != nil {
		return "", fmt.Errorf("wait container %q: %w", name, err)
	}
	res, err := op.Response()
	if err != nil {
		return "", fmt.Errorf("container response %q: %w", name, err)
	}
	return res.(*containerspb.Container).Id, nil
}

// ---------------------------------------------------------------------------
// 40.8 — API Gateway creation
// ---------------------------------------------------------------------------

func (c *YandexCloudClient) stepAPIGateway(ctx context.Context, mgCfg *MGConfig, _ *UFConfig) error {
	if mgCfg.APIGateway.Name == "" {
		return nil
	}

	// Idempotent: check if already exists
	list, err := c.sdk.Serverless().APIGateway().ApiGateway().List(ctx, &apigwpb.ListApiGatewayRequest{
		FolderId: c.folderID,
	})
	if err != nil {
		return fmt.Errorf("list API gateways: %w", err)
	}
	for _, gw := range list.ApiGateways {
		if gw.Name == mgCfg.APIGateway.Name {
			c.apiGatewayURL = "https://" + gw.Domain
			return nil
		}
	}

	// Ensure the API Gateway integration service account has permission to invoke Serverless Containers.
	gwSAID := c.saIDByName(mgCfg.APIGateway.ServiceAccount)
	if gwSAID == "" {
		gwSAID = c.saIDByName(mgCfg.FastAPIApp.ServiceAccount)
	}
	if gwSAID == "" && len(c.serviceAccounts) > 0 {
		gwSAID = c.serviceAccounts[0].ID
	}
	if gwSAID != "" {
		if err := c.ensureServiceAccountRole(ctx, gwSAID, "serverless.containers.invoker", "serverless.containers.editor", "serverless.containers.admin", "editor", "admin"); err != nil {
			return fmt.Errorf("ensure serverless.containers.invoker role for API gateway SA: %w", err)
		}
	}

	specYAML, err := c.resolveOpenAPISpec(mgCfg)
	if err != nil {
		return err
	}

	op, err := c.sdk.WrapOperation(c.sdk.Serverless().APIGateway().ApiGateway().Create(ctx, &apigwpb.CreateApiGatewayRequest{
		FolderId:    c.folderID,
		Name:        mgCfg.APIGateway.Name,
		Description: mgCfg.APIGateway.Description,
		Spec: &apigwpb.CreateApiGatewayRequest_OpenapiSpec{
			OpenapiSpec: specYAML,
		},
	}))
	if err != nil {
		return fmt.Errorf("create API gateway: %w", err)
	}

	if err := op.Wait(ctx); err != nil {
		return fmt.Errorf("wait API gateway: %w", err)
	}
	res, err := op.Response()
	if err != nil {
		return fmt.Errorf("API gateway response: %w", err)
	}
	gw := res.(*apigwpb.ApiGateway)
	c.apiGatewayURL = "https://" + gw.Domain
	return nil
}

func (c *YandexCloudClient) resolveOpenAPISpec(mgCfg *MGConfig) (string, error) {
	if mgCfg.APIGateway.SpecPath != "" {
		data, err := os.ReadFile(mgCfg.APIGateway.SpecPath)
		if err != nil {
			return "", fmt.Errorf("read API gateway spec_path %q: %w", mgCfg.APIGateway.SpecPath, err)
		}
		return string(data), nil
	}
	return c.generateOpenAPISpec(mgCfg), nil
}

// generateOpenAPISpec builds an OpenAPI 3.0 spec that routes all MotherGoose API,
// webhook, runner, binary management, and internal endpoints to the MotherGoose
// serverless container.
func (c *YandexCloudClient) generateOpenAPISpec(mgCfg *MGConfig) string {
	saID := c.saIDByName(mgCfg.APIGateway.ServiceAccount)
	if saID == "" {
		saID = c.saIDByName(mgCfg.FastAPIApp.ServiceAccount)
	}
	if saID == "" && len(c.serviceAccounts) > 0 {
		saID = c.serviceAccounts[0].ID
	}

	integration := fmt.Sprintf(`      x-yc-apigateway-integration:
        type: serverless_containers
        container_id: "%s"
        service_account_id: "%s"`, c.mgContainerID, saID)

	return fmt.Sprintf(`openapi: 3.0.0
info:
  title: %s
  version: "1.0"
paths:
  /health:
    get:
%s
      operationId: health
      responses:
        '200':
          description: OK
  /webhooks/gitlab:
    post:
%s
      operationId: webhookGitlab
      responses:
        '202':
          description: Accepted
  /internal/sync-git:
    post:
%s
      operationId: syncGit
      responses:
        '202':
          description: Accepted
  /internal/health-check:
    post:
%s
      operationId: healthCheck
      responses:
        '200':
          description: OK
  /eggs:
    get:
%s
      operationId: listEggs
      responses:
        '200':
          description: OK
    post:
%s
      operationId: createOrUpdateEgg
      responses:
        '200':
          description: OK
  /eggs/{name}:
    get:
%s
      operationId: getEgg
      parameters:
        - name: name
          in: path
          required: true
          schema:
            type: string
      responses:
        '200':
          description: OK
  /eggs/{name}/status:
    get:
%s
      operationId: getEggStatus
      parameters:
        - name: name
          in: path
          required: true
          schema:
            type: string
      responses:
        '200':
          description: OK
  /eggs/{name}/plans:
    get:
%s
      operationId: listDeploymentPlans
      parameters:
        - name: name
          in: path
          required: true
          schema:
            type: string
      responses:
        '200':
          description: OK
  /eggs/{name}/plans/{plan_id}:
    get:
%s
      operationId: getDeploymentPlan
      parameters:
        - name: name
          in: path
          required: true
          schema:
            type: string
        - name: plan_id
          in: path
          required: true
          schema:
            type: string
      responses:
        '200':
          description: OK
  /eggs/{name}/deploy:
    post:
%s
      operationId: triggerEggDeploy
      parameters:
        - name: name
          in: path
          required: true
          schema:
            type: string
      responses:
        '202':
          description: Accepted
  /runners:
    get:
%s
      operationId: listRunners
      responses:
        '200':
          description: OK
  /runners/{runner_id}:
    get:
%s
      operationId: getRunner
      parameters:
        - name: runner_id
          in: path
          required: true
          schema:
            type: string
      responses:
        '200':
          description: OK
    delete:
%s
      operationId: terminateRunner
      parameters:
        - name: runner_id
          in: path
          required: true
          schema:
            type: string
      responses:
        '202':
          description: Accepted
  /runners/{runner_id}/heartbeat:
    post:
%s
      operationId: runnerHeartbeat
      parameters:
        - name: runner_id
          in: path
          required: true
          schema:
            type: string
      responses:
        '200':
          description: OK
  /runners/{runner_id}/metrics:
    post:
%s
      operationId: runnerMetrics
      parameters:
        - name: runner_id
          in: path
          required: true
          schema:
            type: string
      responses:
        '200':
          description: OK
  /{url+}:
    x-yc-apigateway-any-method:
%s
      operationId: proxyAny
      parameters:
        - name: url
          in: path
          required: false
          schema:
            type: string
      responses:
        '200':
          description: OK
`,
		mgCfg.APIGateway.Name,
		integration,
		integration,
		integration,
		integration,
		integration,
		integration,
		integration,
		integration,
		integration,
		integration,
		integration,
		integration,
		integration,
		integration,
		integration,
		integration,
		integration,
	)
}

// ---------------------------------------------------------------------------
// 40.9 — Timer trigger creation
// ---------------------------------------------------------------------------

func (c *YandexCloudClient) stepTimerTriggers(ctx context.Context, mgCfg *MGConfig, _ *UFConfig) error {
	tCfg := mgCfg.GitSyncTrigger
	if tCfg.Schedule == "" {
		return nil
	}

	const triggerName = "git-sync"

	// Idempotent: skip if already exists
	list, err := c.sdk.Serverless().Triggers().Trigger().List(ctx, &triggerspb.ListTriggersRequest{
		FolderId: c.folderID,
	})
	if err != nil {
		return fmt.Errorf("list triggers: %w", err)
	}
	for _, t := range list.Triggers {
		if t.Name == triggerName {
			return nil
		}
	}

	saID := c.saIDByName(tCfg.ServiceAccount)
	if saID == "" {
		for _, info := range c.serviceAccounts {
			saID = info.ID
			break
		}
	}

	if saID != "" {
		if err := c.ensureServiceAccountRole(ctx, saID, "serverless.containers.invoker", "serverless.containers.editor", "serverless.containers.admin", "editor", "admin"); err != nil {
			return fmt.Errorf("ensure serverless.containers.invoker role for trigger SA: %w", err)
		}
	}

	op, err := c.sdk.WrapOperation(c.sdk.Serverless().Triggers().Trigger().Create(ctx, &triggerspb.CreateTriggerRequest{
		FolderId: c.folderID,
		Name:     triggerName,
		Rule: &triggerspb.Trigger_Rule{
			Rule: &triggerspb.Trigger_Rule_Timer{
				Timer: &triggerspb.Trigger_Timer{
					CronExpression: tCfg.Schedule,
					Action: &triggerspb.Trigger_Timer_InvokeContainerWithRetry{
						InvokeContainerWithRetry: &triggerspb.InvokeContainerWithRetry{
							ContainerId:      c.mgContainerID,
							Path:             "/internal/sync-git",
							ServiceAccountId: saID,
						},
					},
				},
			},
		},
	}))
	if err != nil {
		return fmt.Errorf("create git-sync trigger: %w", err)
	}
	return op.Wait(ctx)
}

// ---------------------------------------------------------------------------
// 40.10 — Initial Git sync trigger
// ---------------------------------------------------------------------------

func (c *YandexCloudClient) stepInitialSync(ctx context.Context, _ *MGConfig, _ *UFConfig) error {
	if c.apiGatewayURL == "" {
		return fmt.Errorf("API gateway URL not set")
	}

	syncURL := c.apiGatewayURL + "/internal/sync-git"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, syncURL, bytes.NewReader([]byte("{}")))
	if err != nil {
		return fmt.Errorf("build request for %s: %w", syncURL, err)
	}
	req.Header.Set("Content-Type", "application/json")

	hc := c.httpClient
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("POST %s: %w", syncURL, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode >= 300 {
		return fmt.Errorf("sync-git returned %d", resp.StatusCode)
	}

	fmt.Printf("\nBootstrap complete.\n")
	fmt.Printf("API Gateway URL: %s\n", c.apiGatewayURL)
	fmt.Printf("Configure GitLab webhooks to: %s/webhooks/gitlab\n", c.apiGatewayURL)
	return nil
}
