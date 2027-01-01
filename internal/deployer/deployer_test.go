package deployer

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type stubCloudDeployer struct {
	deployCalls int
	lastMG      *MGConfig
	lastUF      *UFConfig
	deployErr   error
	statusMap   map[string]string
}

func (s *stubCloudDeployer) DeployBackendInfrastructure(_ context.Context, mgCfg *MGConfig, ufCfg *UFConfig) error {
	s.deployCalls++
	s.lastMG = mgCfg
	s.lastUF = ufCfg
	return s.deployErr
}

func (s *stubCloudDeployer) GetStatus(_ context.Context, resourceID string) (string, error) {
	if st, ok := s.statusMap[resourceID]; ok {
		return st, nil
	}
	return "", fmt.Errorf("not found: %s", resourceID)
}

func TestDeployer_DispatchAndStatus(t *testing.T) {
	ctx := context.Background()
	awsStub := &stubCloudDeployer{statusMap: map[string]string{"lambda:mg": "Active"}}
	ycStub := &stubCloudDeployer{statusMap: map[string]string{"container:mg": "ACTIVE"}}

	dep := NewDeployerWithClients(awsStub, ycStub)

	// Nil config guard
	if err := dep.DeployBackendInfrastructure(ctx, nil, nil); err == nil {
		t.Fatal("expected error when mgCfg is nil")
	}
	if _, err := dep.GetBackendStatus(ctx, nil, "x"); err == nil {
		t.Fatal("expected error when mgCfg is nil in GetBackendStatus")
	}

	// AWS dispatch
	awsMG := &MGConfig{
		Name:  "aws-inst",
		Cloud: CloudBlockConfig{Provider: CloudProviderAWS, AWSRegion: "us-east-1"},
	}
	awsUF := &UFConfig{Name: "aws-uf"}
	if err := dep.DeployBackendInfrastructure(ctx, awsMG, awsUF); err != nil {
		t.Fatalf("AWS dispatch failed: %v", err)
	}
	if awsStub.deployCalls != 1 || awsStub.lastMG != awsMG || awsStub.lastUF != awsUF {
		t.Errorf("AWS stub not invoked properly: calls=%d", awsStub.deployCalls)
	}
	st, err := dep.GetBackendStatus(ctx, awsMG, "lambda:mg")
	if err != nil || st != "Active" {
		t.Errorf("GetBackendStatus AWS = (%q, %v), want (Active, nil)", st, err)
	}

	// Yandex dispatch
	ycMG := &MGConfig{
		Name:  "yc-inst",
		Cloud: CloudBlockConfig{Provider: CloudProviderYandex, YCFolderID: "f1", YCCloudID: "c1"},
	}
	if err := dep.DeployBackendInfrastructure(ctx, ycMG, nil); err != nil {
		t.Fatalf("Yandex dispatch failed: %v", err)
	}
	if ycStub.deployCalls != 1 || ycStub.lastMG != ycMG {
		t.Errorf("Yandex stub not invoked properly: calls=%d", ycStub.deployCalls)
	}
	st, err = dep.GetBackendStatus(ctx, ycMG, "container:mg")
	if err != nil || st != "ACTIVE" {
		t.Errorf("GetBackendStatus YC = (%q, %v), want (ACTIVE, nil)", st, err)
	}

	// Unsupported provider
	badMG := &MGConfig{
		Name:  "bad",
		Cloud: CloudBlockConfig{Provider: CloudProvider("gcp")},
	}
	if err := dep.DeployBackendInfrastructure(ctx, badMG, nil); err == nil {
		t.Fatal("expected error for unsupported cloud provider")
	}
}

func TestYandexCloudClient_GenerateOpenAPISpecAndEnvDefaults(t *testing.T) {
	yc := &YandexCloudClient{
		folderID:         "b1gfolder123",
		cloudID:          "b1gcloud456",
		databaseEndpoint: "grpcs://ydb.serverless.yandexcloud.net:2135/?database=/ru-central1/b1g/etn",
		taskQueueURL:     "https://message-queue.api.cloud.yandex.net/b1g/000/mg-tasks",
		mgContainerID:    "bba123container",
		serviceAccounts: []serviceAccountInfo{
			{Name: "mg-sa", ID: "aje-mg-sa"},
			{Name: "gw-sa", ID: "aje-gw-sa"},
		},
	}

	mg := &MGConfig{
		Name: "yc_prod",
		APIGateway: APIGatewayConfig{
			Name:           "polar-gw",
			ServiceAccount: "gw-sa",
		},
		FastAPIApp: ServerlessContainerConfig{
			Name:           "mg-api",
			ServiceAccount: "mg-sa",
			Environment: map[string]string{
				"MOTHERGOOSE_LOG_LEVEL": "WARNING",
			},
		},
		Queues: MotherGooseQueuesConfig{
			TaskQueue: QueueConfig{Name: "mg-tasks"},
		},
		Storage: StorageConfig{
			BucketName: "polar-storage",
			Region:     "ru-central1",
		},
	}

	spec := yc.generateOpenAPISpec(mg)

	requiredRoutes := []string{
		"/health:",
		"/webhooks/gitlab:",
		"/internal/sync-git:",
		"/internal/health-check:",
		"/eggs:",
		"operationId: createOrUpdateEgg",
		"/eggs/{name}:",
		"/eggs/{name}/status:",
		"/eggs/{name}/plans:",
		"/eggs/{name}/plans/{plan_id}:",
		"/eggs/{name}/deploy:",
		"/runners:",
		"/runners/{runner_id}:",
		"/runners/{runner_id}/heartbeat:",
		"/runners/{runner_id}/metrics:",
		"/{url+}:",
		`container_id: "bba123container"`,
		`service_account_id: "aje-gw-sa"`,
	}
	for _, snippet := range requiredRoutes {
		if !strings.Contains(spec, snippet) {
			t.Errorf("generated OpenAPI spec missing %q", snippet)
		}
	}

	// Custom SpecPath resolution
	specFile := filepath.Join(t.TempDir(), "custom-openapi.yaml")
	if err := os.WriteFile(specFile, []byte("openapi: 3.0.0\ninfo:\n  title: custom\n"), 0644); err != nil {
		t.Fatalf("write custom spec: %v", err)
	}
	mgWithSpec := *mg
	mgWithSpec.APIGateway.SpecPath = specFile
	resolvedSpec, err := yc.resolveOpenAPISpec(&mgWithSpec)
	if err != nil {
		t.Fatalf("resolveOpenAPISpec failed: %v", err)
	}
	if !strings.Contains(resolvedSpec, "title: custom") {
		t.Errorf("expected custom spec file content, got: %s", resolvedSpec)
	}

	// Environment variable merging for MG and UF
	mgEnv := yc.buildMGEnvironment(mg, mg.FastAPIApp.Environment)
	if mgEnv["MOTHERGOOSE_DB_BACKEND"] != "ydb" {
		t.Errorf("expected MOTHERGOOSE_DB_BACKEND=ydb, got %q", mgEnv["MOTHERGOOSE_DB_BACKEND"])
	}
	if mgEnv["MOTHERGOOSE_YDB_ENDPOINT"] != yc.databaseEndpoint {
		t.Errorf("expected MOTHERGOOSE_YDB_ENDPOINT=%q, got %q", yc.databaseEndpoint, mgEnv["MOTHERGOOSE_YDB_ENDPOINT"])
	}
	if mgEnv["MOTHERGOOSE_S3_BUCKET"] != "polar-storage" {
		t.Errorf("expected MOTHERGOOSE_S3_BUCKET=polar-storage, got %q", mgEnv["MOTHERGOOSE_S3_BUCKET"])
	}
	if mgEnv["MOTHERGOOSE_CELERY_BROKER_URL"] != yc.taskQueueURL {
		t.Errorf("expected MOTHERGOOSE_CELERY_BROKER_URL=%q, got %q", yc.taskQueueURL, mgEnv["MOTHERGOOSE_CELERY_BROKER_URL"])
	}
	if mgEnv["MOTHERGOOSE_YC_FOLDER_ID"] != "b1gfolder123" {
		t.Errorf("expected MOTHERGOOSE_YC_FOLDER_ID=b1gfolder123, got %q", mgEnv["MOTHERGOOSE_YC_FOLDER_ID"])
	}
	if mgEnv["MOTHERGOOSE_LOG_LEVEL"] != "WARNING" {
		t.Errorf("expected user env override MOTHERGOOSE_LOG_LEVEL=WARNING preserved, got %q", mgEnv["MOTHERGOOSE_LOG_LEVEL"])
	}

	ufEnv := yc.buildUFEnvironment(mg, map[string]string{"CUSTOM": "1"})
	if ufEnv["UGLYFOX_DB_BACKEND"] != "ydb" ||
		ufEnv["UGLYFOX_YDB_ENDPOINT"] != yc.databaseEndpoint ||
		ufEnv["UGLYFOX_CELERY_BROKER_URL"] != yc.taskQueueURL ||
		ufEnv["UGLYFOX_MOTHERGOOSE_QUEUE"] != "mg-tasks" ||
		ufEnv["CUSTOM"] != "1" {
		t.Errorf("unexpected UF environment map: %+v", ufEnv)
	}
}

func TestYandexCloudClient_CredentialsAndStatusValidation(t *testing.T) {
	t.Setenv("YC_IAM_TOKEN", "test-iam-token")
	t.Setenv("YC_TOKEN", "")
	t.Setenv("YC_OAUTH_TOKEN", "")
	t.Setenv("YC_SERVICE_ACCOUNT_KEY_FILE", "")

	creds, err := resolveYCCredentials()
	if err != nil || creds == nil {
		t.Fatalf("resolveYCCredentials with YC_IAM_TOKEN failed: %v", err)
	}

	t.Setenv("YC_IAM_TOKEN", "")
	t.Setenv("YC_OAUTH_TOKEN", "test-oauth-token")
	creds, err = resolveYCCredentials()
	if err != nil || creds == nil {
		t.Fatalf("resolveYCCredentials with YC_OAUTH_TOKEN failed: %v", err)
	}

	t.Setenv("YC_OAUTH_TOKEN", "")
	t.Setenv("YC_SERVICE_ACCOUNT_KEY_FILE", "/nonexistent/sa-key.json")
	if _, err := resolveYCCredentials(); err == nil {
		t.Fatal("expected error for nonexistent YC_SERVICE_ACCOUNT_KEY_FILE")
	}

	yc := &YandexCloudClient{folderID: "f1"}
	if err := yc.DeployBackendInfrastructure(context.Background(), nil, nil); err == nil {
		t.Fatal("expected error when mgCfg is nil")
	}
	if _, err := yc.GetStatus(context.Background(), ""); err == nil {
		t.Fatal("expected error for empty resourceID")
	}
	if _, err := yc.GetStatus(context.Background(), "container:mg"); err == nil {
		t.Fatal("expected error when SDK is nil")
	}
}
