package deployer

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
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

func TestYandexCloudClient_ResolveAWSCompatCredentials_EnvFiltering(t *testing.T) {
	ctx := context.Background()
	yc := &YandexCloudClient{folderID: "b1gfolder123"}

	// 1. YC_ACCESS_KEY_ID takes top priority
	t.Setenv("YC_ACCESS_KEY_ID", "YCAJ-explicit-yc")
	t.Setenv("YC_SECRET_ACCESS_KEY", "yc-secret")
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIAIOSFODNN7EXAMPLE")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "aws-secret")

	ak, sk, err := yc.resolveAWSCompatCredentials(ctx)
	if err != nil || ak != "YCAJ-explicit-yc" || sk != "yc-secret" {
		t.Fatalf("expected YC_ACCESS_KEY_ID credentials, got (%q, %q, %v)", ak, sk, err)
	}

	// 2. Amazon AWS credentials (AKIA...) in shell must NOT be sent to Yandex Cloud YMQ
	t.Setenv("YC_ACCESS_KEY_ID", "")
	t.Setenv("YC_SECRET_ACCESS_KEY", "")
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIAIOSFODNN7EXAMPLE")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "aws-secret")

	if _, _, err := yc.resolveAWSCompatCredentials(ctx); err == nil {
		t.Fatal("expected AKIA Amazon AWS key to be ignored when resolving Yandex YMQ credentials")
	}

	// 3. Yandex static key stored in AWS_ACCESS_KEY_ID (YCAJ...) is accepted
	t.Setenv("AWS_ACCESS_KEY_ID", "YCAJE1234567890ABCDE")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "yc-via-aws-env-secret")

	ak, sk, err = yc.resolveAWSCompatCredentials(ctx)
	if err != nil || ak != "YCAJE1234567890ABCDE" || sk != "yc-via-aws-env-secret" {
		t.Fatalf("expected YCAJ key in AWS_ACCESS_KEY_ID to be accepted, got (%q, %q, %v)", ak, sk, err)
	}
}

func TestYandexCloudClient_YMQAuthRetryAndQueueProvisioning(t *testing.T) {
	ctx := context.Background()
	t.Setenv("YC_ACCESS_KEY_ID", "YCAJE1234567890ABCDE")
	t.Setenv("YC_SECRET_ACCESS_KEY", "yc-test-secret")

	var authFailuresRemaining atomic.Int32
	authFailuresRemaining.Store(2) // Simulate 2 transient IAM propagation failures

	createdAttrs := make(map[string]map[string]string)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		target := r.Header.Get("X-Amz-Target")
		w.Header().Set("Content-Type", "application/x-amz-json-1.0")

		if authFailuresRemaining.Add(-1) >= 0 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"__type":"com.amazonaws.sqs#AccessDeniedException","message":"IAM authorization error."}`))
			return
		}

		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)

		switch target {
		case "AmazonSQS.GetQueueUrl":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"__type":"com.amazonaws.sqs#QueueDoesNotExist","message":"The specified queue does not exist."}`))

		case "AmazonSQS.CreateQueue":
			qName, _ := body["QueueName"].(string)
			attrs := map[string]string{}
			if rawAttrs, ok := body["Attributes"].(map[string]any); ok {
				for k, v := range rawAttrs {
					if sv, ok := v.(string); ok {
						attrs[k] = sv
					}
				}
			}
			createdAttrs[qName] = attrs
			qURL := fmt.Sprintf("https://message-queue.api.cloud.yandex.net/b1gfolder123/000/%s", qName)
			_ = json.NewEncoder(w).Encode(map[string]any{"QueueUrl": qURL})

		case "AmazonSQS.GetQueueAttributes":
			qURL, _ := body["QueueUrl"].(string)
			parts := strings.Split(qURL, "/")
			qName := parts[len(parts)-1]
			arn := fmt.Sprintf("yrn:yc:ymq:ru-central1:b1gfolder123:%s", qName)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Attributes": map[string]string{"QueueArn": arn},
			})

		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	var sleepCalls int
	yc := &YandexCloudClient{
		folderID:    "b1gfolder123",
		ymqEndpoint: srv.URL,
		httpClient:  srv.Client(),
		sleepFn: func(_ context.Context, _ time.Duration) error {
			sleepCalls++
			return nil
		},
	}

	mg := &MGConfig{
		Name: "default",
		Queues: MotherGooseQueuesConfig{
			DLQ:       QueueConfig{Name: "mg-tasks-dlq", MessageRetention: 86400},
			TaskQueue: QueueConfig{Name: "mg-tasks", VisibilityTimeout: 30, MessageRetention: 86400},
		},
	}

	if err := yc.stepMessageQueues(ctx, mg, nil); err != nil {
		t.Fatalf("stepMessageQueues failed after transient IAM propagation errors: %v", err)
	}
	if sleepCalls < 2 {
		t.Errorf("expected at least 2 retry backoff sleeps, got %d", sleepCalls)
	}
	if yc.taskQueueURL == "" {
		t.Error("expected taskQueueURL to be populated")
	}

	redrive := createdAttrs["mg-tasks"]["RedrivePolicy"]
	expectedRedrive := `{"deadLetterTargetArn":"yrn:yc:ymq:ru-central1:b1gfolder123:mg-tasks-dlq","maxReceiveCount":5}`
	if redrive != expectedRedrive {
		t.Errorf("RedrivePolicy = %q, want %q", redrive, expectedRedrive)
	}

	// Persistent AccessDeniedException surfaces actionable role guidance
	authFailuresRemaining.Store(100)
	err := yc.stepMessageQueues(ctx, mg, nil)
	if err == nil || !strings.Contains(err.Error(), "ymq.admin") {
		t.Errorf("expected persistent AccessDenied error to mention ymq.admin role, got: %v", err)
	}
}
