package deployer

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os/exec"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/apigatewayv2"
	apigwtypes "github.com/aws/aws-sdk-go-v2/service/apigatewayv2/types"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	ddbtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/ecr"
	ecrtypes "github.com/aws/aws-sdk-go-v2/service/ecr/types"
	"github.com/aws/aws-sdk-go-v2/service/eventbridge"
	ebtypes "github.com/aws/aws-sdk-go-v2/service/eventbridge/types"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	sqstypes "github.com/aws/aws-sdk-go-v2/service/sqs/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/polar-gosling/gosling/internal/spinner"
)

// Compile-time interface check.
var _ CloudDeployer = (*AWSClient)(nil)

const (
	lambdaBasicExecutionPolicyARN = "arn:aws:iam::aws:policy/service-role/AWSLambdaBasicExecutionRole"
	defaultLambdaMemoryMB         = 512
	minLambdaMemoryMB             = 128
	maxLambdaMemoryMB             = 10240
	defaultLambdaTimeoutSeconds   = 60
	maxLambdaTimeoutSeconds       = 900
)

// polarGoslingDynamoTables defines the logical DynamoDB tables required by MotherGoose and UglyFox.
var polarGoslingDynamoTables = []struct {
	Name   string
	GSIKey string // optional string GSI partition key
}{
	{Name: "runners", GSIKey: "egg_name"},
	{Name: "egg_configs", GSIKey: "name"},
	{Name: "sync_history"},
	{Name: "deployment_plans", GSIKey: "egg_name"},
	{Name: "audit_logs"},
	{Name: "binary_versions"},
}

// Narrow AWS SDK client interfaces for dependency injection and deterministic testing.

type awsIAMAPI interface {
	GetRole(ctx context.Context, params *iam.GetRoleInput, optFns ...func(*iam.Options)) (*iam.GetRoleOutput, error)
	CreateRole(ctx context.Context, params *iam.CreateRoleInput, optFns ...func(*iam.Options)) (*iam.CreateRoleOutput, error)
	AttachRolePolicy(ctx context.Context, params *iam.AttachRolePolicyInput, optFns ...func(*iam.Options)) (*iam.AttachRolePolicyOutput, error)
	PutRolePolicy(ctx context.Context, params *iam.PutRolePolicyInput, optFns ...func(*iam.Options)) (*iam.PutRolePolicyOutput, error)
}

type awsDynamoDBAPI interface {
	DescribeTable(ctx context.Context, params *dynamodb.DescribeTableInput, optFns ...func(*dynamodb.Options)) (*dynamodb.DescribeTableOutput, error)
	CreateTable(ctx context.Context, params *dynamodb.CreateTableInput, optFns ...func(*dynamodb.Options)) (*dynamodb.CreateTableOutput, error)
}

type awsS3API interface {
	HeadBucket(ctx context.Context, params *s3.HeadBucketInput, optFns ...func(*s3.Options)) (*s3.HeadBucketOutput, error)
	CreateBucket(ctx context.Context, params *s3.CreateBucketInput, optFns ...func(*s3.Options)) (*s3.CreateBucketOutput, error)
	PutPublicAccessBlock(ctx context.Context, params *s3.PutPublicAccessBlockInput, optFns ...func(*s3.Options)) (*s3.PutPublicAccessBlockOutput, error)
	PutBucketEncryption(ctx context.Context, params *s3.PutBucketEncryptionInput, optFns ...func(*s3.Options)) (*s3.PutBucketEncryptionOutput, error)
}

type awsSQSAPI interface {
	GetQueueUrl(ctx context.Context, params *sqs.GetQueueUrlInput, optFns ...func(*sqs.Options)) (*sqs.GetQueueUrlOutput, error)
	CreateQueue(ctx context.Context, params *sqs.CreateQueueInput, optFns ...func(*sqs.Options)) (*sqs.CreateQueueOutput, error)
	GetQueueAttributes(ctx context.Context, params *sqs.GetQueueAttributesInput, optFns ...func(*sqs.Options)) (*sqs.GetQueueAttributesOutput, error)
}

type awsECRAPI interface {
	DescribeRepositories(ctx context.Context, params *ecr.DescribeRepositoriesInput, optFns ...func(*ecr.Options)) (*ecr.DescribeRepositoriesOutput, error)
	CreateRepository(ctx context.Context, params *ecr.CreateRepositoryInput, optFns ...func(*ecr.Options)) (*ecr.CreateRepositoryOutput, error)
	GetAuthorizationToken(ctx context.Context, params *ecr.GetAuthorizationTokenInput, optFns ...func(*ecr.Options)) (*ecr.GetAuthorizationTokenOutput, error)
}

type awsLambdaAPI interface {
	GetFunction(ctx context.Context, params *lambda.GetFunctionInput, optFns ...func(*lambda.Options)) (*lambda.GetFunctionOutput, error)
	CreateFunction(ctx context.Context, params *lambda.CreateFunctionInput, optFns ...func(*lambda.Options)) (*lambda.CreateFunctionOutput, error)
	UpdateFunctionCode(ctx context.Context, params *lambda.UpdateFunctionCodeInput, optFns ...func(*lambda.Options)) (*lambda.UpdateFunctionCodeOutput, error)
	UpdateFunctionConfiguration(ctx context.Context, params *lambda.UpdateFunctionConfigurationInput, optFns ...func(*lambda.Options)) (*lambda.UpdateFunctionConfigurationOutput, error)
	AddPermission(ctx context.Context, params *lambda.AddPermissionInput, optFns ...func(*lambda.Options)) (*lambda.AddPermissionOutput, error)
	ListEventSourceMappings(ctx context.Context, params *lambda.ListEventSourceMappingsInput, optFns ...func(*lambda.Options)) (*lambda.ListEventSourceMappingsOutput, error)
	CreateEventSourceMapping(ctx context.Context, params *lambda.CreateEventSourceMappingInput, optFns ...func(*lambda.Options)) (*lambda.CreateEventSourceMappingOutput, error)
}

type awsAPIGatewayV2API interface {
	GetApis(ctx context.Context, params *apigatewayv2.GetApisInput, optFns ...func(*apigatewayv2.Options)) (*apigatewayv2.GetApisOutput, error)
	GetApi(ctx context.Context, params *apigatewayv2.GetApiInput, optFns ...func(*apigatewayv2.Options)) (*apigatewayv2.GetApiOutput, error)
	CreateApi(ctx context.Context, params *apigatewayv2.CreateApiInput, optFns ...func(*apigatewayv2.Options)) (*apigatewayv2.CreateApiOutput, error)
	GetIntegrations(ctx context.Context, params *apigatewayv2.GetIntegrationsInput, optFns ...func(*apigatewayv2.Options)) (*apigatewayv2.GetIntegrationsOutput, error)
	CreateIntegration(ctx context.Context, params *apigatewayv2.CreateIntegrationInput, optFns ...func(*apigatewayv2.Options)) (*apigatewayv2.CreateIntegrationOutput, error)
	GetRoutes(ctx context.Context, params *apigatewayv2.GetRoutesInput, optFns ...func(*apigatewayv2.Options)) (*apigatewayv2.GetRoutesOutput, error)
	CreateRoute(ctx context.Context, params *apigatewayv2.CreateRouteInput, optFns ...func(*apigatewayv2.Options)) (*apigatewayv2.CreateRouteOutput, error)
	GetStage(ctx context.Context, params *apigatewayv2.GetStageInput, optFns ...func(*apigatewayv2.Options)) (*apigatewayv2.GetStageOutput, error)
	CreateStage(ctx context.Context, params *apigatewayv2.CreateStageInput, optFns ...func(*apigatewayv2.Options)) (*apigatewayv2.CreateStageOutput, error)
}

type awsEventBridgeAPI interface {
	DescribeRule(ctx context.Context, params *eventbridge.DescribeRuleInput, optFns ...func(*eventbridge.Options)) (*eventbridge.DescribeRuleOutput, error)
	PutRule(ctx context.Context, params *eventbridge.PutRuleInput, optFns ...func(*eventbridge.Options)) (*eventbridge.PutRuleOutput, error)
	PutTargets(ctx context.Context, params *eventbridge.PutTargetsInput, optFns ...func(*eventbridge.Options)) (*eventbridge.PutTargetsOutput, error)
}

type awsSTSAPI interface {
	GetCallerIdentity(ctx context.Context, params *sts.GetCallerIdentityInput, optFns ...func(*sts.Options)) (*sts.GetCallerIdentityOutput, error)
}

// ecrImagePushFunc authenticates against an ECR endpoint and pushes a source image to target.
type ecrImagePushFunc func(ctx context.Context, registryEndpoint, username, password, source, target string) error

// AWSClient wraps the AWS SDK for Go v2 for deploying backend infrastructure.
// Note: Individual runner deployment is handled by MotherGoose using OpenTofu.
type AWSClient struct {
	region       string
	iam          awsIAMAPI
	dynamodb     awsDynamoDBAPI
	s3           awsS3API
	sqs          awsSQSAPI
	ecr          awsECRAPI
	lambda       awsLambdaAPI
	apigatewayv2 awsAPIGatewayV2API
	eventbridge  awsEventBridgeAPI
	sts          awsSTSAPI

	imagePusher  ecrImagePushFunc
	httpClient   *http.Client
	pollInterval time.Duration
	stepRunner   func(msg string, fn func() error) error

	// Populated during deployment for cross-step references (reset on each run).
	accountID     string
	roleARNs      map[string]string
	defaultRole   string
	tablePrefix   string
	taskQueueURL  string
	taskQueueARN  string
	mgLambdaARN   string
	mgLambdaName  string
	apiGatewayID  string
	apiGatewayURL string
}

// NewAWSClient creates a new AWS client configured for the specified region.
func NewAWSClient(ctx context.Context, region string) (*AWSClient, error) {
	var opts []func(*config.LoadOptions) error
	if region != "" {
		opts = append(opts, config.WithRegion(region))
	}
	cfg, err := config.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("failed to load AWS config: %w", err)
	}

	resolvedRegion := region
	if resolvedRegion == "" {
		resolvedRegion = cfg.Region
	}

	return &AWSClient{
		region:       resolvedRegion,
		iam:          iam.NewFromConfig(cfg),
		dynamodb:     dynamodb.NewFromConfig(cfg),
		s3:           s3.NewFromConfig(cfg),
		sqs:          sqs.NewFromConfig(cfg),
		ecr:          ecr.NewFromConfig(cfg),
		lambda:       lambda.NewFromConfig(cfg),
		apigatewayv2: apigatewayv2.NewFromConfig(cfg),
		eventbridge:  eventbridge.NewFromConfig(cfg),
		sts:          sts.NewFromConfig(cfg),
		imagePusher:  ecrDockerLoginPullTagPush,
		httpClient:   &http.Client{Timeout: 30 * time.Second},
		pollInterval: 2 * time.Second,
	}, nil
}

// Region returns the AWS region configured on this client.
func (c *AWSClient) Region() string {
	return c.region
}

// APIGatewayID returns the identifier of the deployed API Gateway after bootstrap.
func (c *AWSClient) APIGatewayID() string {
	return c.apiGatewayID
}

// APIGatewayURL returns the HTTPS endpoint of the deployed API Gateway after bootstrap.
func (c *AWSClient) APIGatewayURL() string {
	return c.apiGatewayURL
}

func (c *AWSClient) resetRunState() {
	c.accountID = ""
	c.roleARNs = make(map[string]string)
	c.defaultRole = ""
	c.tablePrefix = ""
	c.taskQueueURL = ""
	c.taskQueueARN = ""
	c.mgLambdaARN = ""
	c.mgLambdaName = ""
	c.apiGatewayID = ""
	c.apiGatewayURL = ""
}

// DeployBackendInfrastructure deploys MotherGoose, UglyFox, DynamoDB, S3, SQS, ECR,
// API Gateway v2, and EventBridge triggers using the parsed MG and UF .fly configurations.
func (c *AWSClient) DeployBackendInfrastructure(ctx context.Context, mgCfg *MGConfig, ufCfg *UFConfig) error {
	if mgCfg == nil {
		return fmt.Errorf("mothergoose config must not be nil")
	}
	c.resetRunState()

	steps := []struct {
		msg string
		fn  func(context.Context, *MGConfig, *UFConfig) error
	}{
		{"Creating IAM roles", c.stepIAMRoles},
		{"Creating DynamoDB tables", c.stepDynamoDBTables},
		{"Creating storage buckets", c.stepStorageBuckets},
		{"Creating message queues", c.stepMessageQueues},
		{"Creating container registry and pushing images", c.stepContainerRegistry},
		{"Deploying MotherGoose functions", c.stepMGLambdas},
		{"Deploying UglyFox functions", c.stepUFLambdas},
		{"Creating API Gateway", c.stepAPIGateway},
		{"Creating EventBridge triggers", c.stepEventBridgeTriggers},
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

// GetStatus retrieves the current status of an AWS backend infrastructure resource.
// resourceID accepts typed prefixes ("lambda:<name>", "dynamodb:<table>", "s3:<bucket>",
// "sqs:<queue>", "apigateway:<id-or-name>", "rule:<name>", "ecr:<repo>", "iam:<role>"),
// full AWS ARNs ("arn:aws:..."), or bare resource names.
func (c *AWSClient) GetStatus(ctx context.Context, resourceID string) (string, error) {
	resourceID = strings.TrimSpace(resourceID)
	if resourceID == "" {
		return "", fmt.Errorf("resourceID must not be empty")
	}

	// Handle AWS ARNs directly.
	if strings.HasPrefix(resourceID, "arn:aws:") {
		return c.statusByARN(ctx, resourceID)
	}

	// Handle explicit "<kind>:<name>" prefixes.
	if idx := strings.IndexByte(resourceID, ':'); idx > 0 {
		kind := strings.ToLower(resourceID[:idx])
		target := resourceID[idx+1:]
		if target == "" {
			return "", fmt.Errorf("missing resource identifier after %q prefix", kind+":")
		}
		return c.statusByKind(ctx, kind, target)
	}

	// Fallback: probe common backend resource types by name/ID.
	if status, err := c.lambdaStatus(ctx, resourceID); err == nil {
		return status, nil
	}
	if status, err := c.apiGatewayStatus(ctx, resourceID); err == nil {
		return status, nil
	}
	if status, err := c.dynamoTableStatus(ctx, resourceID); err == nil {
		return status, nil
	}
	if status, err := c.s3BucketStatus(ctx, resourceID); err == nil {
		return status, nil
	}
	if status, err := c.sqsQueueStatus(ctx, resourceID); err == nil {
		return status, nil
	}
	if status, err := c.eventBridgeRuleStatus(ctx, resourceID); err == nil {
		return status, nil
	}

	return "", fmt.Errorf("AWS resource %q not found", resourceID)
}

func (c *AWSClient) statusByARN(ctx context.Context, arn string) (string, error) {
	parts := strings.SplitN(arn, ":", 6)
	if len(parts) < 6 {
		return "", fmt.Errorf("invalid AWS ARN %q", arn)
	}
	service := parts[2]
	resource := parts[5]

	switch service {
	case "lambda":
		return c.lambdaStatus(ctx, arn)
	case "dynamodb":
		name := strings.TrimPrefix(resource, "table/")
		return c.dynamoTableStatus(ctx, name)
	case "s3":
		bucket := strings.SplitN(resource, "/", 2)[0]
		return c.s3BucketStatus(ctx, bucket)
	case "sqs":
		return c.sqsQueueStatus(ctx, resource)
	case "events":
		name := strings.TrimPrefix(resource, "rule/")
		if slash := strings.LastIndexByte(name, '/'); slash >= 0 {
			name = name[slash+1:]
		}
		return c.eventBridgeRuleStatus(ctx, name)
	case "ecr":
		repo := strings.TrimPrefix(resource, "repository/")
		return c.ecrRepoStatus(ctx, repo)
	case "iam":
		role := strings.TrimPrefix(resource, "role/")
		if slash := strings.LastIndexByte(role, '/'); slash >= 0 {
			role = role[slash+1:]
		}
		return c.iamRoleStatus(ctx, role)
	default:
		return "", fmt.Errorf("unsupported AWS service %q in ARN %q", service, arn)
	}
}

func (c *AWSClient) statusByKind(ctx context.Context, kind, target string) (string, error) {
	switch kind {
	case "lambda", "function":
		return c.lambdaStatus(ctx, target)
	case "dynamodb", "table":
		return c.dynamoTableStatus(ctx, target)
	case "s3", "bucket":
		return c.s3BucketStatus(ctx, target)
	case "sqs", "queue":
		return c.sqsQueueStatus(ctx, target)
	case "apigateway", "apigw":
		return c.apiGatewayStatus(ctx, target)
	case "rule", "eventbridge", "trigger":
		return c.eventBridgeRuleStatus(ctx, target)
	case "ecr", "registry":
		return c.ecrRepoStatus(ctx, target)
	case "iam", "role":
		return c.iamRoleStatus(ctx, target)
	default:
		return "", fmt.Errorf("unsupported AWS resource kind %q", kind)
	}
}

func (c *AWSClient) lambdaStatus(ctx context.Context, nameOrARN string) (string, error) {
	out, err := c.lambda.GetFunction(ctx, &lambda.GetFunctionInput{
		FunctionName: aws.String(nameOrARN),
	})
	if err != nil {
		return "", err
	}
	if out.Configuration != nil && out.Configuration.State != "" {
		return string(out.Configuration.State), nil
	}
	return "ACTIVE", nil
}

func (c *AWSClient) dynamoTableStatus(ctx context.Context, tableName string) (string, error) {
	out, err := c.dynamodb.DescribeTable(ctx, &dynamodb.DescribeTableInput{
		TableName: aws.String(tableName),
	})
	if err != nil {
		return "", err
	}
	if out.Table != nil && out.Table.TableStatus != "" {
		return string(out.Table.TableStatus), nil
	}
	return "ACTIVE", nil
}

func (c *AWSClient) s3BucketStatus(ctx context.Context, bucket string) (string, error) {
	_, err := c.s3.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String(bucket)})
	if err != nil {
		return "", err
	}
	return "ACTIVE", nil
}

func (c *AWSClient) sqsQueueStatus(ctx context.Context, queueName string) (string, error) {
	out, err := c.sqs.GetQueueUrl(ctx, &sqs.GetQueueUrlInput{QueueName: aws.String(queueName)})
	if err != nil || out.QueueUrl == nil {
		return "", fmt.Errorf("queue %q not found: %w", queueName, err)
	}
	return "ACTIVE", nil
}

func (c *AWSClient) apiGatewayStatus(ctx context.Context, idOrName string) (string, error) {
	if out, err := c.apigatewayv2.GetApi(ctx, &apigatewayv2.GetApiInput{ApiId: aws.String(idOrName)}); err == nil && out.ApiId != nil {
		return "ACTIVE", nil
	}
	var nextToken *string
	for {
		list, err := c.apigatewayv2.GetApis(ctx, &apigatewayv2.GetApisInput{NextToken: nextToken})
		if err != nil {
			return "", err
		}
		for _, api := range list.Items {
			if aws.ToString(api.Name) == idOrName || aws.ToString(api.ApiId) == idOrName {
				return "ACTIVE", nil
			}
		}
		if list.NextToken == nil || *list.NextToken == "" {
			break
		}
		nextToken = list.NextToken
	}
	return "", fmt.Errorf("API gateway %q not found", idOrName)
}

func (c *AWSClient) eventBridgeRuleStatus(ctx context.Context, ruleName string) (string, error) {
	out, err := c.eventbridge.DescribeRule(ctx, &eventbridge.DescribeRuleInput{
		Name: aws.String(ruleName),
	})
	if err != nil {
		return "", err
	}
	if out.State != "" {
		return string(out.State), nil
	}
	return "ENABLED", nil
}

func (c *AWSClient) ecrRepoStatus(ctx context.Context, repoName string) (string, error) {
	out, err := c.ecr.DescribeRepositories(ctx, &ecr.DescribeRepositoriesInput{
		RepositoryNames: []string{repoName},
	})
	if err != nil {
		return "", err
	}
	if len(out.Repositories) == 0 {
		return "", fmt.Errorf("ECR repository %q not found", repoName)
	}
	return "ACTIVE", nil
}

func (c *AWSClient) iamRoleStatus(ctx context.Context, roleName string) (string, error) {
	out, err := c.iam.GetRole(ctx, &iam.GetRoleInput{RoleName: aws.String(roleName)})
	if err != nil || out.Role == nil {
		return "", fmt.Errorf("IAM role %q not found: %w", roleName, err)
	}
	return "ACTIVE", nil
}

// ---------------------------------------------------------------------------
// Step 1 — IAM execution role creation
// ---------------------------------------------------------------------------

func (c *AWSClient) stepIAMRoles(ctx context.Context, mgCfg *MGConfig, ufCfg *UFConfig) error {
	accountID, err := c.resolveAccountID(ctx, mgCfg)
	if err != nil {
		return err
	}
	c.accountID = accountID

	accounts := append([]ServiceAccountConfig{}, mgCfg.ServiceAccounts...)
	if ufCfg != nil && ufCfg.ServiceAccount.Name != "" {
		accounts = append(accounts, ufCfg.ServiceAccount)
	}

	// Ensure every referenced service_account name (or a default role when omitted) is provisioned.
	seen := make(map[string]bool, len(accounts))
	for _, sa := range accounts {
		if sa.Name != "" {
			seen[sa.Name] = true
		}
	}

	for _, refName := range []string{
		mgCfg.FastAPIApp.ServiceAccount,
		mgCfg.APIGateway.ServiceAccount,
		mgCfg.GitSyncTrigger.ServiceAccount,
	} {
		if refName != "" && !seen[refName] {
			accounts = append(accounts, ServiceAccountConfig{
				Name:        refName,
				Description: fmt.Sprintf("Polar Gosling execution role for %s", refName),
			})
			seen[refName] = true
		}
	}
	if ufCfg != nil && ufCfg.Workers.ServiceAccount != "" && !seen[ufCfg.Workers.ServiceAccount] {
		accounts = append(accounts, ServiceAccountConfig{
			Name:        ufCfg.Workers.ServiceAccount,
			Description: fmt.Sprintf("Polar Gosling execution role for %s", ufCfg.Workers.ServiceAccount),
		})
		seen[ufCfg.Workers.ServiceAccount] = true
	}

	if len(accounts) == 0 {
		defaultName := sanitizeAWSName(mgCfg.Name) + "-execution-role"
		accounts = append(accounts, ServiceAccountConfig{
			Name:        defaultName,
			Description: fmt.Sprintf("Polar Gosling default execution role for %s", mgCfg.Name),
		})
	}

	inlinePolicyDoc, err := c.buildBaselineInlinePolicy(mgCfg)
	if err != nil {
		return fmt.Errorf("build IAM inline policy: %w", err)
	}

	for _, sa := range accounts {
		arn, err := c.ensureIAMRole(ctx, sa, inlinePolicyDoc)
		if err != nil {
			return fmt.Errorf("IAM role %q: %w", sa.Name, err)
		}
		c.roleARNs[sa.Name] = arn
		if c.defaultRole == "" {
			c.defaultRole = arn
		}
	}

	return nil
}

func (c *AWSClient) resolveAccountID(ctx context.Context, mgCfg *MGConfig) (string, error) {
	if strings.TrimSpace(mgCfg.Cloud.AWSAccountID) != "" {
		return strings.TrimSpace(mgCfg.Cloud.AWSAccountID), nil
	}
	if c.sts == nil {
		return "", fmt.Errorf("AWS account ID not set in cloud block and STS client unavailable")
	}
	out, err := c.sts.GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
	if err != nil {
		return "", fmt.Errorf("resolve AWS account ID via STS: %w", err)
	}
	if out.Account == nil || *out.Account == "" {
		return "", fmt.Errorf("STS GetCallerIdentity returned empty account ID")
	}
	return *out.Account, nil
}

func (c *AWSClient) ensureIAMRole(ctx context.Context, sa ServiceAccountConfig, inlinePolicyDoc string) (string, error) {
	var roleARN string

	existing, err := c.iam.GetRole(ctx, &iam.GetRoleInput{
		RoleName: aws.String(sa.Name),
	})
	if err == nil && existing.Role != nil && existing.Role.Arn != nil {
		roleARN = *existing.Role.Arn
	} else {
		var noSuch *iamtypes.NoSuchEntityException
		if !errors.As(err, &noSuch) {
			return "", fmt.Errorf("get role: %w", err)
		}

		trustDoc, err := buildLambdaAssumeRolePolicy(c.accountID)
		if err != nil {
			return "", fmt.Errorf("marshal trust policy: %w", err)
		}
		desc := sa.Description
		if desc == "" {
			desc = fmt.Sprintf("Polar Gosling execution role (%s)", sa.Name)
		}

		created, err := c.iam.CreateRole(ctx, &iam.CreateRoleInput{
			RoleName:                 aws.String(sa.Name),
			Description:              aws.String(desc),
			AssumeRolePolicyDocument: aws.String(trustDoc),
			Tags: []iamtypes.Tag{
				{Key: aws.String("polar-gosling"), Value: aws.String("true")},
			},
		})
		if err != nil {
			return "", fmt.Errorf("create role: %w", err)
		}
		if created.Role == nil || created.Role.Arn == nil {
			return "", fmt.Errorf("create role %q returned empty ARN", sa.Name)
		}
		roleARN = *created.Role.Arn
	}

	// Ensure AWSLambdaBasicExecutionRole is attached.
	if _, err := c.iam.AttachRolePolicy(ctx, &iam.AttachRolePolicyInput{
		RoleName:  aws.String(sa.Name),
		PolicyArn: aws.String(lambdaBasicExecutionPolicyARN),
	}); err != nil {
		return "", fmt.Errorf("attach basic execution policy: %w", err)
	}

	// Ensure least-privilege baseline inline policy for Polar Gosling resources is up to date.
	if _, err := c.iam.PutRolePolicy(ctx, &iam.PutRolePolicyInput{
		RoleName:       aws.String(sa.Name),
		PolicyName:     aws.String("polar-gosling-backend-access"),
		PolicyDocument: aws.String(inlinePolicyDoc),
	}); err != nil {
		return "", fmt.Errorf("put inline policy: %w", err)
	}

	// Attach any additional explicit AWS managed policy ARNs listed in sa.Roles.
	for _, roleRef := range sa.Roles {
		policyARN := resolveAWSPolicyARN(roleRef)
		if policyARN == "" {
			continue
		}
		if _, err := c.iam.AttachRolePolicy(ctx, &iam.AttachRolePolicyInput{
			RoleName:  aws.String(sa.Name),
			PolicyArn: aws.String(policyARN),
		}); err != nil {
			return "", fmt.Errorf("attach policy %q: %w", policyARN, err)
		}
	}

	return roleARN, nil
}

func buildLambdaAssumeRolePolicy(accountID string) (string, error) {
	stmt := map[string]interface{}{
		"Effect": "Allow",
		"Principal": map[string]interface{}{
			"Service": []string{
				"lambda.amazonaws.com",
				"apigateway.amazonaws.com",
				"events.amazonaws.com",
			},
		},
		"Action": "sts:AssumeRole",
	}
	if accountID != "" {
		stmt["Condition"] = map[string]interface{}{
			"StringEquals": map[string]string{
				"aws:SourceAccount": accountID,
			},
		}
	}
	doc := map[string]interface{}{
		"Version":   "2012-10-17",
		"Statement": []interface{}{stmt},
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func (c *AWSClient) buildBaselineInlinePolicy(mgCfg *MGConfig) (string, error) {
	region := c.region
	if region == "" {
		region = "*"
	}
	acct := c.accountID
	if acct == "" {
		acct = "*"
	}

	var statements []map[string]interface{}

	// DynamoDB access scoped to the Polar Gosling tables in this account/region.
	tablePattern := fmt.Sprintf("arn:aws:dynamodb:%s:%s:table/*", region, acct)
	if mgCfg.Database.Name != "" {
		tablePattern = fmt.Sprintf("arn:aws:dynamodb:%s:%s:table/%s_*", region, acct, mgCfg.Database.Name)
	}
	statements = append(statements, map[string]interface{}{
		"Sid":    "PolarGoslingDynamoDB",
		"Effect": "Allow",
		"Action": []string{
			"dynamodb:BatchGetItem",
			"dynamodb:BatchWriteItem",
			"dynamodb:DeleteItem",
			"dynamodb:DescribeTable",
			"dynamodb:GetItem",
			"dynamodb:PutItem",
			"dynamodb:Query",
			"dynamodb:Scan",
			"dynamodb:UpdateItem",
		},
		"Resource": []string{
			tablePattern,
			tablePattern + "/index/*",
		},
	})

	// S3 unified bucket access.
	if mgCfg.Storage.BucketName != "" {
		bucketARN := fmt.Sprintf("arn:aws:s3:::%s", mgCfg.Storage.BucketName)
		statements = append(statements, map[string]interface{}{
			"Sid":    "PolarGoslingS3",
			"Effect": "Allow",
			"Action": []string{
				"s3:DeleteObject",
				"s3:GetBucketLocation",
				"s3:GetObject",
				"s3:ListBucket",
				"s3:PutObject",
			},
			"Resource": []string{
				bucketARN,
				bucketARN + "/*",
			},
		})
	}

	// SQS queue access (required by Celery workers and Lambda SQS Event Source Mapping).
	var queueARNs []string
	if mgCfg.Queues.TaskQueue.Name != "" {
		queueARNs = append(queueARNs, fmt.Sprintf("arn:aws:sqs:%s:%s:%s", region, acct, mgCfg.Queues.TaskQueue.Name))
	}
	if mgCfg.Queues.DLQ.Name != "" {
		queueARNs = append(queueARNs, fmt.Sprintf("arn:aws:sqs:%s:%s:%s", region, acct, mgCfg.Queues.DLQ.Name))
	}
	if len(queueARNs) == 0 {
		queueARNs = []string{fmt.Sprintf("arn:aws:sqs:%s:%s:*", region, acct)}
	}
	statements = append(statements, map[string]interface{}{
		"Sid":    "PolarGoslingSQS",
		"Effect": "Allow",
		"Action": []string{
			"sqs:ChangeMessageVisibility",
			"sqs:DeleteMessage",
			"sqs:GetQueueAttributes",
			"sqs:GetQueueUrl",
			"sqs:ReceiveMessage",
			"sqs:SendMessage",
		},
		"Resource": queueARNs,
	})

	// Secrets Manager read access for Polar Gosling secrets.
	statements = append(statements, map[string]interface{}{
		"Sid":    "PolarGoslingSecrets",
		"Effect": "Allow",
		"Action": []string{
			"secretsmanager:DescribeSecret",
			"secretsmanager:GetSecretValue",
		},
		"Resource": []string{
			fmt.Sprintf("arn:aws:secretsmanager:%s:%s:secret:polar-gosling/*", region, acct),
		},
	})

	doc := map[string]interface{}{
		"Version":   "2012-10-17",
		"Statement": statements,
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// resolveAWSPolicyARN normalizes a role entry from .fly config into an AWS policy ARN.
// Non-AWS dotted role identifiers (such as Yandex Cloud roles like "ydb.editor") return "".
func resolveAWSPolicyARN(role string) string {
	role = strings.TrimSpace(role)
	if role == "" {
		return ""
	}
	if strings.HasPrefix(role, "arn:aws:") {
		return role
	}
	if strings.Contains(role, ".") {
		return ""
	}
	return "arn:aws:iam::aws:policy/" + role
}

func (c *AWSClient) roleARNForName(name string) string {
	if name != "" {
		if arn, ok := c.roleARNs[name]; ok && arn != "" {
			return arn
		}
	}
	return c.defaultRole
}

// ---------------------------------------------------------------------------
// Step 2 — DynamoDB table creation
// ---------------------------------------------------------------------------

func (c *AWSClient) stepDynamoDBTables(ctx context.Context, mgCfg *MGConfig, _ *UFConfig) error {
	if mgCfg.Database.Name == "" {
		return nil
	}
	c.tablePrefix = mgCfg.Database.Name

	for _, tbl := range polarGoslingDynamoTables {
		fullName := fmt.Sprintf("%s_%s", c.tablePrefix, tbl.Name)
		if err := c.ensureDynamoTable(ctx, fullName, tbl.GSIKey); err != nil {
			return fmt.Errorf("DynamoDB table %q: %w", fullName, err)
		}
	}
	return nil
}

func (c *AWSClient) ensureDynamoTable(ctx context.Context, tableName, gsiKey string) error {
	desc, err := c.dynamodb.DescribeTable(ctx, &dynamodb.DescribeTableInput{
		TableName: aws.String(tableName),
	})
	if err == nil && desc.Table != nil {
		if desc.Table.TableStatus == ddbtypes.TableStatusActive {
			return nil
		}
		return c.waitDynamoTableActive(ctx, tableName)
	}

	var notFound *ddbtypes.ResourceNotFoundException
	if !errors.As(err, &notFound) {
		return fmt.Errorf("describe table: %w", err)
	}

	attrDefs := []ddbtypes.AttributeDefinition{
		{
			AttributeName: aws.String("id"),
			AttributeType: ddbtypes.ScalarAttributeTypeS,
		},
	}
	var gsis []ddbtypes.GlobalSecondaryIndex
	if gsiKey != "" {
		attrDefs = append(attrDefs, ddbtypes.AttributeDefinition{
			AttributeName: aws.String(gsiKey),
			AttributeType: ddbtypes.ScalarAttributeTypeS,
		})
		gsis = append(gsis, ddbtypes.GlobalSecondaryIndex{
			IndexName: aws.String(gsiKey + "_index"),
			KeySchema: []ddbtypes.KeySchemaElement{
				{
					AttributeName: aws.String(gsiKey),
					KeyType:       ddbtypes.KeyTypeHash,
				},
			},
			Projection: &ddbtypes.Projection{
				ProjectionType: ddbtypes.ProjectionTypeAll,
			},
		})
	}

	createReq := &dynamodb.CreateTableInput{
		TableName:            aws.String(tableName),
		BillingMode:          ddbtypes.BillingModePayPerRequest,
		AttributeDefinitions: attrDefs,
		KeySchema: []ddbtypes.KeySchemaElement{
			{
				AttributeName: aws.String("id"),
				KeyType:       ddbtypes.KeyTypeHash,
			},
		},
		Tags: []ddbtypes.Tag{
			{Key: aws.String("polar-gosling"), Value: aws.String("true")},
		},
	}
	if len(gsis) > 0 {
		createReq.GlobalSecondaryIndexes = gsis
	}

	if _, err := c.dynamodb.CreateTable(ctx, createReq); err != nil {
		var inUse *ddbtypes.ResourceInUseException
		if !errors.As(err, &inUse) {
			return fmt.Errorf("create table: %w", err)
		}
	}

	return c.waitDynamoTableActive(ctx, tableName)
}

func (c *AWSClient) waitDynamoTableActive(ctx context.Context, tableName string) error {
	pollCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()

	interval := c.pollInterval
	if interval <= 0 {
		interval = 2 * time.Second
	}

	for {
		out, err := c.dynamodb.DescribeTable(pollCtx, &dynamodb.DescribeTableInput{
			TableName: aws.String(tableName),
		})
		if err != nil {
			return fmt.Errorf("poll table %q: %w", tableName, err)
		}
		if out.Table != nil && out.Table.TableStatus == ddbtypes.TableStatusActive {
			return nil
		}

		select {
		case <-pollCtx.Done():
			return fmt.Errorf("timed out waiting for DynamoDB table %q to become ACTIVE: %w", tableName, pollCtx.Err())
		case <-time.After(interval):
		}
	}
}

// ---------------------------------------------------------------------------
// Step 3 — S3 unified storage bucket creation
// ---------------------------------------------------------------------------

func (c *AWSClient) stepStorageBuckets(ctx context.Context, mgCfg *MGConfig, _ *UFConfig) error {
	if mgCfg.Storage.BucketName == "" {
		return nil
	}

	bucketRegion := mgCfg.Storage.Region
	if bucketRegion == "" {
		bucketRegion = c.region
	}
	if bucketRegion == "" {
		bucketRegion = mgCfg.Cloud.AWSRegion
	}

	_, err := c.s3.HeadBucket(ctx, &s3.HeadBucketInput{
		Bucket: aws.String(mgCfg.Storage.BucketName),
	})
	if err != nil {
		if !isS3BucketMissingError(err) {
			return fmt.Errorf("check S3 bucket %q: %w", mgCfg.Storage.BucketName, err)
		}

		createInput := &s3.CreateBucketInput{
			Bucket: aws.String(mgCfg.Storage.BucketName),
		}
		// AWS S3 rejects LocationConstraint for us-east-1; every other region requires it.
		if bucketRegion != "" && bucketRegion != "us-east-1" {
			createInput.CreateBucketConfiguration = &s3types.CreateBucketConfiguration{
				LocationConstraint: s3types.BucketLocationConstraint(bucketRegion),
			}
		}

		if _, createErr := c.s3.CreateBucket(ctx, createInput); createErr != nil {
			var ownedByYou *s3types.BucketAlreadyOwnedByYou
			if !errors.As(createErr, &ownedByYou) {
				return fmt.Errorf("create S3 bucket %q: %w", mgCfg.Storage.BucketName, createErr)
			}
		}
	}

	// Enforce Block Public Access on the unified storage bucket.
	if _, err := c.s3.PutPublicAccessBlock(ctx, &s3.PutPublicAccessBlockInput{
		Bucket: aws.String(mgCfg.Storage.BucketName),
		PublicAccessBlockConfiguration: &s3types.PublicAccessBlockConfiguration{
			BlockPublicAcls:       aws.Bool(true),
			IgnorePublicAcls:      aws.Bool(true),
			BlockPublicPolicy:     aws.Bool(true),
			RestrictPublicBuckets: aws.Bool(true),
		},
	}); err != nil {
		return fmt.Errorf("configure public access block for %q: %w", mgCfg.Storage.BucketName, err)
	}

	// Enforce default server-side encryption (SSE-S3 / AES256).
	if _, err := c.s3.PutBucketEncryption(ctx, &s3.PutBucketEncryptionInput{
		Bucket: aws.String(mgCfg.Storage.BucketName),
		ServerSideEncryptionConfiguration: &s3types.ServerSideEncryptionConfiguration{
			Rules: []s3types.ServerSideEncryptionRule{
				{
					ApplyServerSideEncryptionByDefault: &s3types.ServerSideEncryptionByDefault{
						SSEAlgorithm: s3types.ServerSideEncryptionAes256,
					},
				},
			},
		},
	}); err != nil {
		return fmt.Errorf("configure encryption for %q: %w", mgCfg.Storage.BucketName, err)
	}

	return nil
}

func isS3BucketMissingError(err error) bool {
	var notFound *s3types.NotFound
	if errors.As(err, &notFound) {
		return true
	}
	var noSuchBucket *s3types.NoSuchBucket
	if errors.As(err, &noSuchBucket) {
		return true
	}
	var respErr interface{ HTTPStatusCode() int }
	if errors.As(err, &respErr) && respErr.HTTPStatusCode() == http.StatusNotFound {
		return true
	}
	return false
}

// ---------------------------------------------------------------------------
// Step 4 — SQS message queue creation
// ---------------------------------------------------------------------------

func (c *AWSClient) stepMessageQueues(ctx context.Context, mgCfg *MGConfig, _ *UFConfig) error {
	dlqARN := ""
	if mgCfg.Queues.DLQ.Name != "" {
		_, arn, err := c.ensureSQSQueue(ctx, mgCfg.Queues.DLQ, "")
		if err != nil {
			return fmt.Errorf("dlq: %w", err)
		}
		dlqARN = arn
	}
	if mgCfg.Queues.TaskQueue.Name != "" {
		queueURL, queueARN, err := c.ensureSQSQueue(ctx, mgCfg.Queues.TaskQueue, dlqARN)
		if err != nil {
			return fmt.Errorf("task queue: %w", err)
		}
		c.taskQueueURL = queueURL
		c.taskQueueARN = queueARN
	}
	return nil
}

func (c *AWSClient) ensureSQSQueue(ctx context.Context, mq QueueConfig, dlqARN string) (string, string, error) {
	var queueURL string
	existing, err := c.sqs.GetQueueUrl(ctx, &sqs.GetQueueUrlInput{
		QueueName: aws.String(mq.Name),
	})
	if err == nil && existing.QueueUrl != nil {
		queueURL = *existing.QueueUrl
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
			attrs["RedrivePolicy"] = fmt.Sprintf(`{"deadLetterTargetArn":"%s","maxReceiveCount":"5"}`, dlqARN)
		}
		created, createErr := c.sqs.CreateQueue(ctx, &sqs.CreateQueueInput{
			QueueName:  aws.String(mq.Name),
			Attributes: attrs,
			Tags: map[string]string{
				"polar-gosling": "true",
			},
		})
		if createErr != nil {
			return "", "", fmt.Errorf("create queue %q: %w", mq.Name, createErr)
		}
		if created.QueueUrl == nil {
			return "", "", fmt.Errorf("create queue %q returned empty QueueUrl", mq.Name)
		}
		queueURL = *created.QueueUrl
	}

	attrOut, err := c.sqs.GetQueueAttributes(ctx, &sqs.GetQueueAttributesInput{
		QueueUrl:       aws.String(queueURL),
		AttributeNames: []sqstypes.QueueAttributeName{sqstypes.QueueAttributeNameQueueArn},
	})
	if err != nil {
		return queueURL, "", fmt.Errorf("get queue ARN for %q: %w", mq.Name, err)
	}
	queueARN := attrOut.Attributes[string(sqstypes.QueueAttributeNameQueueArn)]
	return queueURL, queueARN, nil
}

// ---------------------------------------------------------------------------
// Step 5 — Amazon ECR repository creation and image push
// ---------------------------------------------------------------------------

func (c *AWSClient) stepContainerRegistry(ctx context.Context, mgCfg *MGConfig, ufCfg *UFConfig) error {
	prefix := sanitizeECRNamespace(mgCfg.Name)
	version := mgCfg.ImageVersion
	if version == "" {
		version = "latest"
	}

	mgNeedsPush := mgCfg.FastAPIApp.Image == "" || !isECRImageURI(mgCfg.FastAPIApp.Image)
	ufNeedsPush := ufCfg != nil && ufCfg.Workers.Name != "" &&
		(ufCfg.Workers.Image == "" || !isECRImageURI(ufCfg.Workers.Image))

	mgRepoURI, err := c.ensureECRRepository(ctx, prefix+"/mothergoose")
	if err != nil {
		return fmt.Errorf("mothergoose ECR repository: %w", err)
	}

	var ufRepoURI string
	if ufCfg != nil {
		ufRepoURI, err = c.ensureECRRepository(ctx, prefix+"/uglyfox")
		if err != nil {
			return fmt.Errorf("uglyfox ECR repository: %w", err)
		}
	}

	if !mgNeedsPush && !ufNeedsPush {
		return nil
	}

	endpoint, user, pass, err := c.ecrAuthCredentials(ctx)
	if err != nil {
		return err
	}

	pusher := c.imagePusher
	if pusher == nil {
		pusher = ecrDockerLoginPullTagPush
	}

	if mgNeedsPush {
		mgSource := mgCfg.FastAPIApp.Image
		if mgSource == "" {
			mgSource = fmt.Sprintf("%s:%s", GHCRMotherGooseImage, version)
		}
		mgTarget := fmt.Sprintf("%s:%s", mgRepoURI, version)
		if err := pusher(ctx, endpoint, user, pass, mgSource, mgTarget); err != nil {
			return fmt.Errorf("mothergoose image push: %w", err)
		}
		mgCfg.FastAPIApp.Image = mgTarget
	}

	if ufNeedsPush && ufCfg != nil {
		ufSource := ufCfg.Workers.Image
		if ufSource == "" {
			ufSource = fmt.Sprintf("%s:%s", GHCRUglyFoxImage, version)
		}
		ufTarget := fmt.Sprintf("%s:%s", ufRepoURI, version)
		if err := pusher(ctx, endpoint, user, pass, ufSource, ufTarget); err != nil {
			return fmt.Errorf("uglyfox image push: %w", err)
		}
		ufCfg.Workers.Image = ufTarget
	}

	return nil
}

func (c *AWSClient) ensureECRRepository(ctx context.Context, repoName string) (string, error) {
	desc, err := c.ecr.DescribeRepositories(ctx, &ecr.DescribeRepositoriesInput{
		RepositoryNames: []string{repoName},
	})
	if err == nil && len(desc.Repositories) > 0 && desc.Repositories[0].RepositoryUri != nil {
		return *desc.Repositories[0].RepositoryUri, nil
	}

	var notFound *ecrtypes.RepositoryNotFoundException
	if err != nil && !errors.As(err, &notFound) {
		return "", fmt.Errorf("describe ECR repository %q: %w", repoName, err)
	}

	created, err := c.ecr.CreateRepository(ctx, &ecr.CreateRepositoryInput{
		RepositoryName: aws.String(repoName),
		ImageScanningConfiguration: &ecrtypes.ImageScanningConfiguration{
			ScanOnPush: true,
		},
		Tags: []ecrtypes.Tag{
			{Key: aws.String("polar-gosling"), Value: aws.String("true")},
		},
	})
	if err != nil {
		return "", fmt.Errorf("create ECR repository %q: %w", repoName, err)
	}
	if created.Repository == nil || created.Repository.RepositoryUri == nil {
		return "", fmt.Errorf("create ECR repository %q returned empty URI", repoName)
	}
	return *created.Repository.RepositoryUri, nil
}

func (c *AWSClient) ecrAuthCredentials(ctx context.Context) (endpoint, username, password string, err error) {
	tokOut, err := c.ecr.GetAuthorizationToken(ctx, &ecr.GetAuthorizationTokenInput{})
	if err != nil {
		return "", "", "", fmt.Errorf("get ECR authorization token: %w", err)
	}
	if len(tokOut.AuthorizationData) == 0 || tokOut.AuthorizationData[0].AuthorizationToken == nil {
		return "", "", "", fmt.Errorf("ECR returned empty authorization data")
	}

	authData := tokOut.AuthorizationData[0]
	decoded, err := base64.StdEncoding.DecodeString(*authData.AuthorizationToken)
	if err != nil {
		return "", "", "", fmt.Errorf("decode ECR authorization token: %w", err)
	}
	parts := strings.SplitN(string(decoded), ":", 2)
	if len(parts) != 2 {
		return "", "", "", fmt.Errorf("unexpected ECR authorization token format")
	}
	return aws.ToString(authData.ProxyEndpoint), parts[0], parts[1], nil
}

func ecrDockerLoginPullTagPush(ctx context.Context, registryEndpoint, username, password, source, target string) error {
	if registryEndpoint != "" {
		login := exec.CommandContext(ctx, "docker", "login", "--username", username, "--password-stdin", registryEndpoint)
		login.Stdin = strings.NewReader(password)
		if out, err := login.CombinedOutput(); err != nil {
			return fmt.Errorf("docker login %s: %s: %w", registryEndpoint, string(out), err)
		}
	}
	return dockerPullTagPush(ctx, source, target)
}

func isECRImageURI(image string) bool {
	return strings.Contains(image, ".dkr.ecr.") && strings.Contains(image, ".amazonaws.com/")
}

// ---------------------------------------------------------------------------
// Step 6 — MotherGoose Lambda container functions (FastAPI + Celery worker)
// ---------------------------------------------------------------------------

func (c *AWSClient) stepMGLambdas(ctx context.Context, mgCfg *MGConfig, _ *UFConfig) error {
	if mgCfg.FastAPIApp.Name == "" {
		return nil
	}

	fastAPICfg := mgCfg.FastAPIApp
	fastAPICfg.Environment = c.buildMGEnvironment(mgCfg, mgCfg.FastAPIApp.Environment)

	arn, err := c.ensureLambdaFunction(ctx, fastAPICfg)
	if err != nil {
		return fmt.Errorf("fastapi lambda: %w", err)
	}
	c.mgLambdaARN = arn
	c.mgLambdaName = fastAPICfg.Name

	celeryCfg := ServerlessContainerConfig{
		Name:             mgCfg.FastAPIApp.Name + "-celery",
		Image:            mgCfg.FastAPIApp.Image,
		ServiceAccount:   mgCfg.FastAPIApp.ServiceAccount,
		Memory:           mgCfg.CeleryWorkers.Memory,
		Cores:            mgCfg.CeleryWorkers.Cores,
		ExecutionTimeout: mgCfg.CeleryWorkers.ExecutionTimeout,
		Concurrency:      mgCfg.CeleryWorkers.Concurrency,
		Environment:      fastAPICfg.Environment,
	}
	if celeryCfg.Memory == 0 {
		celeryCfg.Memory = mgCfg.FastAPIApp.Memory
	}

	celeryARN, err := c.ensureLambdaFunction(ctx, celeryCfg)
	if err != nil {
		return fmt.Errorf("celery lambda: %w", err)
	}

	if c.taskQueueARN != "" {
		if err := c.ensureSQSEventSourceMapping(ctx, celeryCfg.Name, celeryARN, c.taskQueueARN); err != nil {
			return fmt.Errorf("celery SQS event source mapping: %w", err)
		}
	}

	return nil
}

// ---------------------------------------------------------------------------
// Step 7 — UglyFox Lambda container function
// ---------------------------------------------------------------------------

func (c *AWSClient) stepUFLambdas(ctx context.Context, mgCfg *MGConfig, ufCfg *UFConfig) error {
	if ufCfg == nil || ufCfg.Workers.Name == "" {
		return nil
	}

	workerCfg := ufCfg.Workers
	if workerCfg.ServiceAccount == "" && ufCfg.ServiceAccount.Name != "" {
		workerCfg.ServiceAccount = ufCfg.ServiceAccount.Name
	}
	workerCfg.Environment = c.buildUFEnvironment(mgCfg, ufCfg.Workers.Environment)

	if _, err := c.ensureLambdaFunction(ctx, workerCfg); err != nil {
		return fmt.Errorf("uglyfox lambda: %w", err)
	}
	return nil
}

func (c *AWSClient) buildMGEnvironment(mgCfg *MGConfig, userEnv map[string]string) map[string]string {
	defaults := map[string]string{
		"MOTHERGOOSE_DB_BACKEND": "dynamodb",
	}
	if c.region != "" {
		defaults["MOTHERGOOSE_AWS_REGION"] = c.region
	}
	if c.tablePrefix != "" {
		defaults["MOTHERGOOSE_DYNAMODB_TABLE_PREFIX"] = c.tablePrefix
	}
	if mgCfg.Storage.BucketName != "" {
		defaults["MOTHERGOOSE_S3_BUCKET"] = mgCfg.Storage.BucketName
	}
	if c.taskQueueURL != "" {
		defaults["MOTHERGOOSE_CELERY_BROKER_URL"] = c.taskQueueURL
	}
	return mergeEnvWithDefaults(userEnv, defaults)
}

func (c *AWSClient) buildUFEnvironment(mgCfg *MGConfig, userEnv map[string]string) map[string]string {
	defaults := map[string]string{
		"UGLYFOX_DB_BACKEND": "dynamodb",
	}
	if c.region != "" {
		defaults["UGLYFOX_AWS_REGION"] = c.region
	}
	if c.tablePrefix != "" {
		defaults["UGLYFOX_DYNAMODB_TABLE_PREFIX"] = c.tablePrefix
	}
	if c.taskQueueURL != "" {
		defaults["UGLYFOX_CELERY_BROKER_URL"] = c.taskQueueURL
	}
	if mgCfg != nil && mgCfg.Queues.TaskQueue.Name != "" {
		defaults["UGLYFOX_MOTHERGOOSE_QUEUE"] = mgCfg.Queues.TaskQueue.Name
	}
	return mergeEnvWithDefaults(userEnv, defaults)
}

func (c *AWSClient) ensureLambdaFunction(ctx context.Context, cfg ServerlessContainerConfig) (string, error) {
	if cfg.Name == "" {
		return "", nil
	}
	if cfg.Image == "" {
		return "", fmt.Errorf("container image URI is required for Lambda function %q", cfg.Name)
	}

	roleARN := c.roleARNForName(cfg.ServiceAccount)
	if roleARN == "" {
		return "", fmt.Errorf("no IAM execution role available for Lambda function %q", cfg.Name)
	}

	memMB := clampInt32(cfg.Memory, defaultLambdaMemoryMB, minLambdaMemoryMB, maxLambdaMemoryMB)
	timeoutSec := parseLambdaTimeoutSeconds(cfg.ExecutionTimeout)

	existing, err := c.lambda.GetFunction(ctx, &lambda.GetFunctionInput{
		FunctionName: aws.String(cfg.Name),
	})
	if err == nil && existing.Configuration != nil && existing.Configuration.FunctionArn != nil {
		fnARN := *existing.Configuration.FunctionArn

		if _, err := c.lambda.UpdateFunctionCode(ctx, &lambda.UpdateFunctionCodeInput{
			FunctionName: aws.String(cfg.Name),
			ImageUri:     aws.String(cfg.Image),
		}); err != nil {
			return "", fmt.Errorf("update code for %q: %w", cfg.Name, err)
		}
		if err := c.waitLambdaReady(ctx, cfg.Name); err != nil {
			return "", err
		}

		updateCfg := &lambda.UpdateFunctionConfigurationInput{
			FunctionName: aws.String(cfg.Name),
			Role:         aws.String(roleARN),
			MemorySize:   aws.Int32(memMB),
			Timeout:      aws.Int32(timeoutSec),
		}
		if len(cfg.Environment) > 0 {
			updateCfg.Environment = &lambdatypes.Environment{Variables: cfg.Environment}
		}
		if _, err := c.lambda.UpdateFunctionConfiguration(ctx, updateCfg); err != nil {
			return "", fmt.Errorf("update configuration for %q: %w", cfg.Name, err)
		}
		if err := c.waitLambdaReady(ctx, cfg.Name); err != nil {
			return "", err
		}
		return fnARN, nil
	}

	var notFound *lambdatypes.ResourceNotFoundException
	if !errors.As(err, &notFound) {
		return "", fmt.Errorf("get function %q: %w", cfg.Name, err)
	}

	createReq := &lambda.CreateFunctionInput{
		FunctionName: aws.String(cfg.Name),
		PackageType:  lambdatypes.PackageTypeImage,
		Code: &lambdatypes.FunctionCode{
			ImageUri: aws.String(cfg.Image),
		},
		Role:       aws.String(roleARN),
		MemorySize: aws.Int32(memMB),
		Timeout:    aws.Int32(timeoutSec),
		Tags: map[string]string{
			"polar-gosling": "true",
		},
	}
	if len(cfg.Environment) > 0 {
		createReq.Environment = &lambdatypes.Environment{Variables: cfg.Environment}
	}

	// Retry briefly if IAM role assumption policy is still propagating in AWS IAM.
	var created *lambda.CreateFunctionOutput
	var createErr error
	interval := c.pollInterval
	if interval <= 0 {
		interval = 2 * time.Second
	}
	for attempt := 0; attempt < 6; attempt++ {
		created, createErr = c.lambda.CreateFunction(ctx, createReq)
		if createErr == nil {
			break
		}
		var invalidParam *lambdatypes.InvalidParameterValueException
		if !errors.As(createErr, &invalidParam) || !strings.Contains(createErr.Error(), "role") {
			return "", fmt.Errorf("create function %q: %w", cfg.Name, createErr)
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(interval):
		}
	}
	if createErr != nil {
		return "", fmt.Errorf("create function %q after IAM propagation retries: %w", cfg.Name, createErr)
	}
	if created.FunctionArn == nil {
		return "", fmt.Errorf("create function %q returned empty ARN", cfg.Name)
	}

	if err := c.waitLambdaReady(ctx, cfg.Name); err != nil {
		return "", err
	}
	return *created.FunctionArn, nil
}

func (c *AWSClient) waitLambdaReady(ctx context.Context, functionName string) error {
	pollCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()

	interval := c.pollInterval
	if interval <= 0 {
		interval = 2 * time.Second
	}

	for {
		out, err := c.lambda.GetFunction(pollCtx, &lambda.GetFunctionInput{
			FunctionName: aws.String(functionName),
		})
		if err != nil {
			return fmt.Errorf("poll Lambda function %q: %w", functionName, err)
		}
		if out.Configuration != nil {
			state := out.Configuration.State
			updateStatus := out.Configuration.LastUpdateStatus
			if state == lambdatypes.StateFailed || updateStatus == lambdatypes.LastUpdateStatusFailed {
				return fmt.Errorf("Lambda function %q entered FAILED state: %s",
					functionName, aws.ToString(out.Configuration.StateReason))
			}
			if (state == "" || state == lambdatypes.StateActive) &&
				updateStatus != lambdatypes.LastUpdateStatusInProgress {
				return nil
			}
		}

		select {
		case <-pollCtx.Done():
			return fmt.Errorf("timed out waiting for Lambda function %q to become ready: %w", functionName, pollCtx.Err())
		case <-time.After(interval):
		}
	}
}

func (c *AWSClient) ensureSQSEventSourceMapping(ctx context.Context, fnName, fnARN, queueARN string) error {
	list, err := c.lambda.ListEventSourceMappings(ctx, &lambda.ListEventSourceMappingsInput{
		FunctionName:   aws.String(fnName),
		EventSourceArn: aws.String(queueARN),
	})
	if err != nil {
		return fmt.Errorf("list event source mappings: %w", err)
	}
	if len(list.EventSourceMappings) > 0 {
		return nil
	}

	_, err = c.lambda.CreateEventSourceMapping(ctx, &lambda.CreateEventSourceMappingInput{
		FunctionName:   aws.String(fnARN),
		EventSourceArn: aws.String(queueARN),
		Enabled:        aws.Bool(true),
		BatchSize:      aws.Int32(1),
	})
	if err != nil {
		var conflict *lambdatypes.ResourceConflictException
		if errors.As(err, &conflict) {
			return nil
		}
		return fmt.Errorf("create event source mapping: %w", err)
	}
	return nil
}

// ---------------------------------------------------------------------------
// Step 8 — Amazon API Gateway HTTP API (v2) creation
// ---------------------------------------------------------------------------

func (c *AWSClient) stepAPIGateway(ctx context.Context, mgCfg *MGConfig, _ *UFConfig) error {
	if mgCfg.APIGateway.Name == "" {
		return nil
	}
	if c.mgLambdaARN == "" {
		return fmt.Errorf("cannot create API Gateway %q: MotherGoose Lambda ARN not set", mgCfg.APIGateway.Name)
	}

	apiID, apiEndpoint, err := c.ensureHTTPAPI(ctx, mgCfg.APIGateway)
	if err != nil {
		return err
	}
	c.apiGatewayID = apiID
	c.apiGatewayURL = strings.TrimRight(apiEndpoint, "/")

	integrationID, err := c.ensureAPIGatewayIntegration(ctx, apiID, c.mgLambdaARN)
	if err != nil {
		return err
	}

	if err := c.ensureAPIGatewayDefaultRoute(ctx, apiID, integrationID); err != nil {
		return err
	}

	if err := c.ensureAPIGatewayDefaultStage(ctx, apiID); err != nil {
		return err
	}

	sourceARN := fmt.Sprintf("arn:aws:execute-api:%s:%s:%s/*/*", c.region, c.accountID, apiID)
	if err := c.ensureLambdaInvokePermission(ctx, c.mgLambdaName, "AllowAPIGatewayInvoke", "apigateway.amazonaws.com", sourceARN); err != nil {
		return fmt.Errorf("grant API Gateway invoke permission: %w", err)
	}

	return nil
}

func (c *AWSClient) ensureHTTPAPI(ctx context.Context, gwCfg APIGatewayConfig) (string, string, error) {
	var nextToken *string
	for {
		list, err := c.apigatewayv2.GetApis(ctx, &apigatewayv2.GetApisInput{NextToken: nextToken})
		if err != nil {
			return "", "", fmt.Errorf("list HTTP APIs: %w", err)
		}
		for _, api := range list.Items {
			if aws.ToString(api.Name) == gwCfg.Name && api.ApiId != nil {
				return *api.ApiId, aws.ToString(api.ApiEndpoint), nil
			}
		}
		if list.NextToken == nil || *list.NextToken == "" {
			break
		}
		nextToken = list.NextToken
	}

	created, err := c.apigatewayv2.CreateApi(ctx, &apigatewayv2.CreateApiInput{
		Name:         aws.String(gwCfg.Name),
		Description:  aws.String(gwCfg.Description),
		ProtocolType: apigwtypes.ProtocolTypeHttp,
		Tags: map[string]string{
			"polar-gosling": "true",
		},
	})
	if err != nil {
		return "", "", fmt.Errorf("create HTTP API %q: %w", gwCfg.Name, err)
	}
	if created.ApiId == nil {
		return "", "", fmt.Errorf("create HTTP API %q returned empty ApiId", gwCfg.Name)
	}
	return *created.ApiId, aws.ToString(created.ApiEndpoint), nil
}

func (c *AWSClient) ensureAPIGatewayIntegration(ctx context.Context, apiID, lambdaARN string) (string, error) {
	list, err := c.apigatewayv2.GetIntegrations(ctx, &apigatewayv2.GetIntegrationsInput{
		ApiId: aws.String(apiID),
	})
	if err != nil {
		return "", fmt.Errorf("list API integrations: %w", err)
	}
	for _, item := range list.Items {
		if aws.ToString(item.IntegrationUri) == lambdaARN && item.IntegrationId != nil {
			return *item.IntegrationId, nil
		}
	}

	created, err := c.apigatewayv2.CreateIntegration(ctx, &apigatewayv2.CreateIntegrationInput{
		ApiId:                aws.String(apiID),
		IntegrationType:      apigwtypes.IntegrationTypeAwsProxy,
		IntegrationUri:       aws.String(lambdaARN),
		IntegrationMethod:    aws.String(http.MethodPost),
		PayloadFormatVersion: aws.String("2.0"),
	})
	if err != nil {
		return "", fmt.Errorf("create API integration: %w", err)
	}
	if created.IntegrationId == nil {
		return "", fmt.Errorf("create API integration returned empty IntegrationId")
	}
	return *created.IntegrationId, nil
}

func (c *AWSClient) ensureAPIGatewayDefaultRoute(ctx context.Context, apiID, integrationID string) error {
	list, err := c.apigatewayv2.GetRoutes(ctx, &apigatewayv2.GetRoutesInput{
		ApiId: aws.String(apiID),
	})
	if err != nil {
		return fmt.Errorf("list API routes: %w", err)
	}
	for _, r := range list.Items {
		if aws.ToString(r.RouteKey) == "$default" {
			return nil
		}
	}

	_, err = c.apigatewayv2.CreateRoute(ctx, &apigatewayv2.CreateRouteInput{
		ApiId:    aws.String(apiID),
		RouteKey: aws.String("$default"),
		Target:   aws.String("integrations/" + integrationID),
	})
	if err != nil {
		return fmt.Errorf("create $default route: %w", err)
	}
	return nil
}

func (c *AWSClient) ensureAPIGatewayDefaultStage(ctx context.Context, apiID string) error {
	_, err := c.apigatewayv2.GetStage(ctx, &apigatewayv2.GetStageInput{
		ApiId:     aws.String(apiID),
		StageName: aws.String("$default"),
	})
	if err == nil {
		return nil
	}
	var notFound *apigwtypes.NotFoundException
	if !errors.As(err, &notFound) {
		return fmt.Errorf("get $default stage: %w", err)
	}

	_, err = c.apigatewayv2.CreateStage(ctx, &apigatewayv2.CreateStageInput{
		ApiId:      aws.String(apiID),
		StageName:  aws.String("$default"),
		AutoDeploy: aws.Bool(true),
	})
	if err != nil {
		return fmt.Errorf("create $default stage: %w", err)
	}
	return nil
}

func (c *AWSClient) ensureLambdaInvokePermission(ctx context.Context, fnName, statementID, principal, sourceARN string) error {
	input := &lambda.AddPermissionInput{
		FunctionName: aws.String(fnName),
		StatementId:  aws.String(statementID),
		Action:       aws.String("lambda:InvokeFunction"),
		Principal:    aws.String(principal),
		SourceArn:    aws.String(sourceARN),
	}
	if c.accountID != "" {
		input.SourceAccount = aws.String(c.accountID)
	}
	_, err := c.lambda.AddPermission(ctx, input)
	if err != nil {
		var conflict *lambdatypes.ResourceConflictException
		if errors.As(err, &conflict) {
			return nil
		}
		return err
	}
	return nil
}

// ---------------------------------------------------------------------------
// Step 9 — Amazon EventBridge periodic Git sync trigger
// ---------------------------------------------------------------------------

func (c *AWSClient) stepEventBridgeTriggers(ctx context.Context, mgCfg *MGConfig, _ *UFConfig) error {
	if mgCfg.GitSyncTrigger.Schedule == "" {
		return nil
	}
	if c.mgLambdaARN == "" {
		return fmt.Errorf("cannot create EventBridge git-sync trigger: MotherGoose Lambda ARN not set")
	}

	scheduleExpr, err := toEventBridgeSchedule(mgCfg.GitSyncTrigger.Schedule)
	if err != nil {
		return fmt.Errorf("invalid git_sync_trigger schedule %q: %w", mgCfg.GitSyncTrigger.Schedule, err)
	}

	ruleName := sanitizeAWSName(mgCfg.Name) + "-git-sync"

	ruleOut, err := c.eventbridge.PutRule(ctx, &eventbridge.PutRuleInput{
		Name:               aws.String(ruleName),
		Description:        aws.String("Polar Gosling periodic Nest Git sync trigger"),
		ScheduleExpression: aws.String(scheduleExpr),
		State:              ebtypes.RuleStateEnabled,
		Tags: []ebtypes.Tag{
			{Key: aws.String("polar-gosling"), Value: aws.String("true")},
		},
	})
	if err != nil {
		return fmt.Errorf("put EventBridge rule %q: %w", ruleName, err)
	}

	ruleARN := aws.ToString(ruleOut.RuleArn)
	if ruleARN == "" {
		ruleARN = fmt.Sprintf("arn:aws:events:%s:%s:rule/%s", c.region, c.accountID, ruleName)
	}

	if err := c.ensureLambdaInvokePermission(ctx, c.mgLambdaName, "AllowEventBridgeGitSync", "events.amazonaws.com", ruleARN); err != nil {
		return fmt.Errorf("grant EventBridge invoke permission: %w", err)
	}

	// Deliver an API Gateway HTTP API v2-compatible payload targeting POST /internal/sync-git
	// so ASGI/Mangum routes the scheduled event identically to HTTP invocations.
	syncPayload := `{"version":"2.0","routeKey":"POST /internal/sync-git","rawPath":"/internal/sync-git","requestContext":{"http":{"method":"POST","path":"/internal/sync-git"}},"body":"{}"}`

	targetsOut, err := c.eventbridge.PutTargets(ctx, &eventbridge.PutTargetsInput{
		Rule: aws.String(ruleName),
		Targets: []ebtypes.Target{
			{
				Id:    aws.String("mothergoose-git-sync"),
				Arn:   aws.String(c.mgLambdaARN),
				Input: aws.String(syncPayload),
			},
		},
	})
	if err != nil {
		return fmt.Errorf("put EventBridge target for %q: %w", ruleName, err)
	}
	if targetsOut != nil && targetsOut.FailedEntryCount > 0 {
		return fmt.Errorf("failed to attach %d EventBridge target(s) to rule %q", targetsOut.FailedEntryCount, ruleName)
	}

	return nil
}

// ---------------------------------------------------------------------------
// Step 10 — Initial Git sync trigger
// ---------------------------------------------------------------------------

func (c *AWSClient) stepInitialSync(ctx context.Context, _ *MGConfig, _ *UFConfig) error {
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

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// toEventBridgeSchedule converts a standard 5-field cron expression (or an already
// wrapped EventBridge "cron(...)" / "rate(...)" expression) into an AWS EventBridge
// schedule expression.
func toEventBridgeSchedule(schedule string) (string, error) {
	s := strings.TrimSpace(schedule)
	if s == "" {
		return "", fmt.Errorf("empty schedule")
	}
	if strings.HasPrefix(s, "cron(") || strings.HasPrefix(s, "rate(") {
		return s, nil
	}

	fields := strings.Fields(s)
	switch len(fields) {
	case 5:
		minField := normalizeEventBridgeCronStep(fields[0])
		hourField := normalizeEventBridgeCronStep(fields[1])
		domField := normalizeEventBridgeCronStep(fields[2])
		monthField := normalizeEventBridgeCronStep(fields[3])
		dowField := normalizeEventBridgeCronStep(fields[4])

		// EventBridge requires either day-of-month or day-of-week to be '?'.
		if domField == "*" && dowField == "*" {
			dowField = "?"
		} else if domField != "*" && dowField == "*" {
			dowField = "?"
		} else if domField == "*" && dowField != "*" {
			domField = "?"
			// Standard cron Sunday=0 maps to EventBridge Sunday=1 (1-7).
			dowField = convertCronDayOfWeekToEventBridge(dowField)
		}
		return fmt.Sprintf("cron(%s %s %s %s %s *)", minField, hourField, domField, monthField, dowField), nil

	case 6:
		return fmt.Sprintf("cron(%s)", strings.Join(fields, " ")), nil

	default:
		return "", fmt.Errorf("expected 5-field or 6-field cron expression, got %d field(s)", len(fields))
	}
}

func normalizeEventBridgeCronStep(field string) string {
	if strings.HasPrefix(field, "*/") {
		return "0/" + strings.TrimPrefix(field, "*/")
	}
	return field
}

func convertCronDayOfWeekToEventBridge(dow string) string {
	// Standard POSIX cron uses 0-6 (0=Sunday, 6=Saturday); EventBridge uses 1-7 (1=Sunday, 7=Saturday).
	mapping := map[string]string{
		"0": "1",
		"1": "2",
		"2": "3",
		"3": "4",
		"4": "5",
		"5": "6",
		"6": "7",
		"7": "1",
	}
	if mapped, ok := mapping[dow]; ok {
		return mapped
	}
	return dow
}

func parseLambdaTimeoutSeconds(raw string) int32 {
	if strings.TrimSpace(raw) == "" {
		return defaultLambdaTimeoutSeconds
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return defaultLambdaTimeoutSeconds
	}
	sec := int(d.Seconds())
	return clampInt32(sec, defaultLambdaTimeoutSeconds, 1, maxLambdaTimeoutSeconds)
}

func clampInt32(val, defaultVal, minVal, maxVal int) int32 {
	if val <= 0 {
		return int32(defaultVal)
	}
	if val < minVal {
		return int32(minVal)
	}
	if val > maxVal {
		return int32(maxVal)
	}
	return int32(val)
}

func sanitizeAWSName(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return "polar-gosling"
	}
	var b strings.Builder
	for _, r := range name {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	return b.String()
}

func sanitizeECRNamespace(name string) string {
	s := strings.ToLower(strings.TrimSpace(name))
	if s == "" {
		return "polar-gosling"
	}
	var b strings.Builder
	for i, r := range s {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			if i == 0 && r >= '0' && r <= '9' {
				b.WriteString("pg-")
			}
			b.WriteRune(r)
		case r == '-' || r == '_':
			if i == 0 {
				b.WriteString("pg")
			}
			b.WriteRune(r)
		default:
			if i == 0 {
				b.WriteString("pg-")
			} else {
				b.WriteByte('-')
			}
		}
	}
	res := strings.Trim(b.String(), "-_")
	if res == "" {
		return "polar-gosling"
	}
	return res
}

// mergeEnvWithDefaults returns a new environment map preserving all keys from userEnv
// while filling in any missing keys from defaults.
func mergeEnvWithDefaults(userEnv, defaults map[string]string) map[string]string {
	merged := make(map[string]string, len(defaults)+len(userEnv))
	for k, v := range defaults {
		if v != "" {
			merged[k] = v
		}
	}
	for k, v := range userEnv {
		merged[k] = v
	}
	return merged
}
