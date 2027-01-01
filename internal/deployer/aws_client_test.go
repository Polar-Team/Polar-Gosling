package deployer

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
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
	"github.com/leanovate/gopter"
	"github.com/leanovate/gopter/gen"
	"github.com/leanovate/gopter/prop"
)

// statefulAWSMock simulates AWS backend infrastructure state across multiple deploy runs.
type statefulAWSMock struct {
	mu sync.Mutex

	accountID   string
	region      string
	syncBaseURL string

	// Stored resources
	roles        map[string]string
	rolePolicies map[string][]string
	inlinePol    map[string]string
	tables       map[string]*ddbtypes.TableDescription
	buckets      map[string]string // bucket -> location constraint
	publicBlock  map[string]bool
	encrypted    map[string]bool
	queues       map[string]string // name -> url
	queueAttrs   map[string]map[string]string
	repos        map[string]string // name -> uri
	functions    map[string]*lambdatypes.FunctionConfiguration
	fnImages     map[string]string
	permissions  map[string]map[string]bool // fn -> statementID -> true
	esms         map[string]string          // fn+source -> uuid
	apis         map[string]apigwtypes.Api  // apiID -> Api
	integrations map[string][]apigwtypes.Integration
	routes       map[string][]apigwtypes.Route
	stages       map[string]map[string]bool
	rules        map[string]ebtypes.RuleState
	ruleExprs    map[string]string
	ruleTargets  map[string][]ebtypes.Target
	pushedImages []string

	// Counters for verifying idempotency
	createRoleCalls        int
	createTableCalls       int
	createBucketCalls      int
	createQueueCalls       int
	createRepoCalls        int
	createFunctionCalls    int
	updateFunctionCalls    int
	createESMCalls         int
	createAPICalls         int
	createIntegrationCalls int
	createRouteCalls       int
	createStageCalls       int

	// Fault injection
	failIAMPropagationAttempts int
	failStep                   string
}

func newStatefulAWSMock(region, syncBaseURL string) *statefulAWSMock {
	return &statefulAWSMock{
		accountID:    "123456789012",
		region:       region,
		syncBaseURL:  syncBaseURL,
		roles:        make(map[string]string),
		rolePolicies: make(map[string][]string),
		inlinePol:    make(map[string]string),
		tables:       make(map[string]*ddbtypes.TableDescription),
		buckets:      make(map[string]string),
		publicBlock:  make(map[string]bool),
		encrypted:    make(map[string]bool),
		queues:       make(map[string]string),
		queueAttrs:   make(map[string]map[string]string),
		repos:        make(map[string]string),
		functions:    make(map[string]*lambdatypes.FunctionConfiguration),
		fnImages:     make(map[string]string),
		permissions:  make(map[string]map[string]bool),
		esms:         make(map[string]string),
		apis:         make(map[string]apigwtypes.Api),
		integrations: make(map[string][]apigwtypes.Integration),
		routes:       make(map[string][]apigwtypes.Route),
		stages:       make(map[string]map[string]bool),
		rules:        make(map[string]ebtypes.RuleState),
		ruleExprs:    make(map[string]string),
		ruleTargets:  make(map[string][]ebtypes.Target),
	}
}

func (m *statefulAWSMock) newClient(hc *http.Client) *AWSClient {
	return &AWSClient{
		region:       m.region,
		iam:          m,
		dynamodb:     m,
		s3:           m,
		sqs:          m,
		ecr:          m,
		lambda:       m,
		apigatewayv2: m,
		eventbridge:  m,
		sts:          m,
		imagePusher: func(_ context.Context, _, _, _, source, target string) error {
			m.mu.Lock()
			defer m.mu.Unlock()
			m.pushedImages = append(m.pushedImages, source+"->"+target)
			return nil
		},
		httpClient:   hc,
		pollInterval: time.Millisecond,
		stepRunner:   func(_ string, fn func() error) error { return fn() },
	}
}

func (m *statefulAWSMock) resetCreateCounters() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.createRoleCalls = 0
	m.createTableCalls = 0
	m.createBucketCalls = 0
	m.createQueueCalls = 0
	m.createRepoCalls = 0
	m.createFunctionCalls = 0
	m.updateFunctionCalls = 0
	m.createESMCalls = 0
	m.createAPICalls = 0
	m.createIntegrationCalls = 0
	m.createRouteCalls = 0
	m.createStageCalls = 0
}

func (m *statefulAWSMock) totalCreateCalls() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.createRoleCalls +
		m.createTableCalls +
		m.createBucketCalls +
		m.createQueueCalls +
		m.createRepoCalls +
		m.createFunctionCalls +
		m.createESMCalls +
		m.createAPICalls +
		m.createIntegrationCalls +
		m.createRouteCalls +
		m.createStageCalls
}

// --- STS ---

func (m *statefulAWSMock) GetCallerIdentity(_ context.Context, _ *sts.GetCallerIdentityInput, _ ...func(*sts.Options)) (*sts.GetCallerIdentityOutput, error) {
	return &sts.GetCallerIdentityOutput{Account: aws.String(m.accountID)}, nil
}

// --- IAM ---

func (m *statefulAWSMock) GetRole(_ context.Context, params *iam.GetRoleInput, _ ...func(*iam.Options)) (*iam.GetRoleOutput, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failStep == "iam" {
		return nil, fmt.Errorf("injected IAM error")
	}
	name := aws.ToString(params.RoleName)
	arn, ok := m.roles[name]
	if !ok {
		return nil, &iamtypes.NoSuchEntityException{Message: aws.String("role not found")}
	}
	return &iam.GetRoleOutput{
		Role: &iamtypes.Role{
			RoleName: aws.String(name),
			Arn:      aws.String(arn),
		},
	}, nil
}

func (m *statefulAWSMock) CreateRole(_ context.Context, params *iam.CreateRoleInput, _ ...func(*iam.Options)) (*iam.CreateRoleOutput, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.createRoleCalls++
	name := aws.ToString(params.RoleName)
	arn := fmt.Sprintf("arn:aws:iam::%s:role/%s", m.accountID, name)
	m.roles[name] = arn
	return &iam.CreateRoleOutput{
		Role: &iamtypes.Role{
			RoleName: aws.String(name),
			Arn:      aws.String(arn),
		},
	}, nil
}

func (m *statefulAWSMock) AttachRolePolicy(_ context.Context, params *iam.AttachRolePolicyInput, _ ...func(*iam.Options)) (*iam.AttachRolePolicyOutput, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	role := aws.ToString(params.RoleName)
	pol := aws.ToString(params.PolicyArn)
	m.rolePolicies[role] = append(m.rolePolicies[role], pol)
	return &iam.AttachRolePolicyOutput{}, nil
}

func (m *statefulAWSMock) PutRolePolicy(_ context.Context, params *iam.PutRolePolicyInput, _ ...func(*iam.Options)) (*iam.PutRolePolicyOutput, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.inlinePol[aws.ToString(params.RoleName)] = aws.ToString(params.PolicyDocument)
	return &iam.PutRolePolicyOutput{}, nil
}

// --- DynamoDB ---

func (m *statefulAWSMock) DescribeTable(_ context.Context, params *dynamodb.DescribeTableInput, _ ...func(*dynamodb.Options)) (*dynamodb.DescribeTableOutput, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failStep == "dynamodb" {
		return nil, fmt.Errorf("injected DynamoDB error")
	}
	name := aws.ToString(params.TableName)
	tbl, ok := m.tables[name]
	if !ok {
		return nil, &ddbtypes.ResourceNotFoundException{Message: aws.String("table not found")}
	}
	return &dynamodb.DescribeTableOutput{Table: tbl}, nil
}

func (m *statefulAWSMock) CreateTable(_ context.Context, params *dynamodb.CreateTableInput, _ ...func(*dynamodb.Options)) (*dynamodb.CreateTableOutput, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.createTableCalls++
	name := aws.ToString(params.TableName)
	desc := &ddbtypes.TableDescription{
		TableName:   aws.String(name),
		TableStatus: ddbtypes.TableStatusActive,
		TableArn:    aws.String(fmt.Sprintf("arn:aws:dynamodb:%s:%s:table/%s", m.region, m.accountID, name)),
	}
	m.tables[name] = desc
	return &dynamodb.CreateTableOutput{TableDescription: desc}, nil
}

// --- S3 ---

func (m *statefulAWSMock) HeadBucket(_ context.Context, params *s3.HeadBucketInput, _ ...func(*s3.Options)) (*s3.HeadBucketOutput, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failStep == "s3" {
		return nil, fmt.Errorf("injected S3 error")
	}
	name := aws.ToString(params.Bucket)
	if _, ok := m.buckets[name]; !ok {
		return nil, &s3types.NotFound{Message: aws.String("not found")}
	}
	return &s3.HeadBucketOutput{}, nil
}

func (m *statefulAWSMock) CreateBucket(_ context.Context, params *s3.CreateBucketInput, _ ...func(*s3.Options)) (*s3.CreateBucketOutput, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.createBucketCalls++
	name := aws.ToString(params.Bucket)
	loc := ""
	if params.CreateBucketConfiguration != nil {
		loc = string(params.CreateBucketConfiguration.LocationConstraint)
	}
	// Mirror real AWS S3 rule: us-east-1 rejects explicit LocationConstraint="us-east-1".
	if loc == "us-east-1" {
		return nil, fmt.Errorf("InvalidLocationConstraint: us-east-1 must not set LocationConstraint")
	}
	m.buckets[name] = loc
	return &s3.CreateBucketOutput{}, nil
}

func (m *statefulAWSMock) PutPublicAccessBlock(_ context.Context, params *s3.PutPublicAccessBlockInput, _ ...func(*s3.Options)) (*s3.PutPublicAccessBlockOutput, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cfg := params.PublicAccessBlockConfiguration
	m.publicBlock[aws.ToString(params.Bucket)] = cfg != nil &&
		aws.ToBool(cfg.BlockPublicAcls) &&
		aws.ToBool(cfg.IgnorePublicAcls) &&
		aws.ToBool(cfg.BlockPublicPolicy) &&
		aws.ToBool(cfg.RestrictPublicBuckets)
	return &s3.PutPublicAccessBlockOutput{}, nil
}

func (m *statefulAWSMock) PutBucketEncryption(_ context.Context, params *s3.PutBucketEncryptionInput, _ ...func(*s3.Options)) (*s3.PutBucketEncryptionOutput, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.encrypted[aws.ToString(params.Bucket)] = true
	return &s3.PutBucketEncryptionOutput{}, nil
}

// --- SQS ---

func (m *statefulAWSMock) GetQueueUrl(_ context.Context, params *sqs.GetQueueUrlInput, _ ...func(*sqs.Options)) (*sqs.GetQueueUrlOutput, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	name := aws.ToString(params.QueueName)
	u, ok := m.queues[name]
	if !ok {
		return nil, &sqstypes.QueueDoesNotExist{Message: aws.String("no queue")}
	}
	return &sqs.GetQueueUrlOutput{QueueUrl: aws.String(u)}, nil
}

func (m *statefulAWSMock) CreateQueue(_ context.Context, params *sqs.CreateQueueInput, _ ...func(*sqs.Options)) (*sqs.CreateQueueOutput, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.createQueueCalls++
	name := aws.ToString(params.QueueName)
	u := fmt.Sprintf("https://sqs.%s.amazonaws.com/%s/%s", m.region, m.accountID, name)
	m.queues[name] = u
	copied := make(map[string]string, len(params.Attributes)+1)
	for k, v := range params.Attributes {
		copied[k] = v
	}
	copied[string(sqstypes.QueueAttributeNameQueueArn)] = fmt.Sprintf("arn:aws:sqs:%s:%s:%s", m.region, m.accountID, name)
	m.queueAttrs[u] = copied
	return &sqs.CreateQueueOutput{QueueUrl: aws.String(u)}, nil
}

func (m *statefulAWSMock) GetQueueAttributes(_ context.Context, params *sqs.GetQueueAttributesInput, _ ...func(*sqs.Options)) (*sqs.GetQueueAttributesOutput, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	u := aws.ToString(params.QueueUrl)
	attrs, ok := m.queueAttrs[u]
	if !ok {
		return nil, fmt.Errorf("unknown queue URL %q", u)
	}
	return &sqs.GetQueueAttributesOutput{Attributes: attrs}, nil
}

// --- ECR ---

func (m *statefulAWSMock) DescribeRepositories(_ context.Context, params *ecr.DescribeRepositoriesInput, _ ...func(*ecr.Options)) (*ecr.DescribeRepositoriesOutput, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []ecrtypes.Repository
	for _, name := range params.RepositoryNames {
		uri, ok := m.repos[name]
		if !ok {
			return nil, &ecrtypes.RepositoryNotFoundException{Message: aws.String("not found")}
		}
		out = append(out, ecrtypes.Repository{
			RepositoryName: aws.String(name),
			RepositoryUri:  aws.String(uri),
		})
	}
	return &ecr.DescribeRepositoriesOutput{Repositories: out}, nil
}

func (m *statefulAWSMock) CreateRepository(_ context.Context, params *ecr.CreateRepositoryInput, _ ...func(*ecr.Options)) (*ecr.CreateRepositoryOutput, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.createRepoCalls++
	name := aws.ToString(params.RepositoryName)
	uri := fmt.Sprintf("%s.dkr.ecr.%s.amazonaws.com/%s", m.accountID, m.region, name)
	m.repos[name] = uri
	return &ecr.CreateRepositoryOutput{
		Repository: &ecrtypes.Repository{
			RepositoryName: aws.String(name),
			RepositoryUri:  aws.String(uri),
		},
	}, nil
}

func (m *statefulAWSMock) GetAuthorizationToken(_ context.Context, _ *ecr.GetAuthorizationTokenInput, _ ...func(*ecr.Options)) (*ecr.GetAuthorizationTokenOutput, error) {
	tok := base64.StdEncoding.EncodeToString([]byte("AWS:mock-ecr-token"))
	return &ecr.GetAuthorizationTokenOutput{
		AuthorizationData: []ecrtypes.AuthorizationData{
			{
				AuthorizationToken: aws.String(tok),
				ProxyEndpoint:      aws.String(fmt.Sprintf("https://%s.dkr.ecr.%s.amazonaws.com", m.accountID, m.region)),
			},
		},
	}, nil
}

// --- Lambda ---

func (m *statefulAWSMock) GetFunction(_ context.Context, params *lambda.GetFunctionInput, _ ...func(*lambda.Options)) (*lambda.GetFunctionOutput, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := aws.ToString(params.FunctionName)
	// Support lookup by function name or ARN.
	if idx := strings.LastIndex(key, ":function:"); idx >= 0 {
		key = key[idx+len(":function:"):]
	}
	fn, ok := m.functions[key]
	if !ok {
		return nil, &lambdatypes.ResourceNotFoundException{Message: aws.String("function not found")}
	}
	return &lambda.GetFunctionOutput{Configuration: fn}, nil
}

func (m *statefulAWSMock) CreateFunction(_ context.Context, params *lambda.CreateFunctionInput, _ ...func(*lambda.Options)) (*lambda.CreateFunctionOutput, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failIAMPropagationAttempts > 0 {
		m.failIAMPropagationAttempts--
		return nil, &lambdatypes.InvalidParameterValueException{
			Message: aws.String("The role defined for the function cannot be assumed by Lambda."),
		}
	}
	m.createFunctionCalls++
	name := aws.ToString(params.FunctionName)
	arn := fmt.Sprintf("arn:aws:lambda:%s:%s:function:%s", m.region, m.accountID, name)
	var envResp *lambdatypes.EnvironmentResponse
	if params.Environment != nil {
		copied := make(map[string]string, len(params.Environment.Variables))
		for k, v := range params.Environment.Variables {
			copied[k] = v
		}
		envResp = &lambdatypes.EnvironmentResponse{Variables: copied}
	}
	cfg := &lambdatypes.FunctionConfiguration{
		FunctionName:     aws.String(name),
		FunctionArn:      aws.String(arn),
		Role:             params.Role,
		MemorySize:       params.MemorySize,
		Timeout:          params.Timeout,
		PackageType:      params.PackageType,
		State:            lambdatypes.StateActive,
		LastUpdateStatus: lambdatypes.LastUpdateStatusSuccessful,
		Environment:      envResp,
	}
	m.functions[name] = cfg
	if params.Code != nil {
		m.fnImages[name] = aws.ToString(params.Code.ImageUri)
	}
	return &lambda.CreateFunctionOutput{
		FunctionName: aws.String(name),
		FunctionArn:  aws.String(arn),
		State:        lambdatypes.StateActive,
	}, nil
}

func (m *statefulAWSMock) UpdateFunctionCode(_ context.Context, params *lambda.UpdateFunctionCodeInput, _ ...func(*lambda.Options)) (*lambda.UpdateFunctionCodeOutput, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.updateFunctionCalls++
	name := aws.ToString(params.FunctionName)
	m.fnImages[name] = aws.ToString(params.ImageUri)
	return &lambda.UpdateFunctionCodeOutput{FunctionName: aws.String(name)}, nil
}

func (m *statefulAWSMock) UpdateFunctionConfiguration(_ context.Context, params *lambda.UpdateFunctionConfigurationInput, _ ...func(*lambda.Options)) (*lambda.UpdateFunctionConfigurationOutput, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	name := aws.ToString(params.FunctionName)
	if fn, ok := m.functions[name]; ok {
		fn.Role = params.Role
		fn.MemorySize = params.MemorySize
		fn.Timeout = params.Timeout
		if params.Environment != nil {
			fn.Environment = &lambdatypes.EnvironmentResponse{Variables: params.Environment.Variables}
		}
	}
	return &lambda.UpdateFunctionConfigurationOutput{FunctionName: aws.String(name)}, nil
}

func (m *statefulAWSMock) AddPermission(_ context.Context, params *lambda.AddPermissionInput, _ ...func(*lambda.Options)) (*lambda.AddPermissionOutput, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	fn := aws.ToString(params.FunctionName)
	sid := aws.ToString(params.StatementId)
	if m.permissions[fn] == nil {
		m.permissions[fn] = make(map[string]bool)
	}
	if m.permissions[fn][sid] {
		return nil, &lambdatypes.ResourceConflictException{Message: aws.String("statement exists")}
	}
	m.permissions[fn][sid] = true
	return &lambda.AddPermissionOutput{}, nil
}

func (m *statefulAWSMock) ListEventSourceMappings(_ context.Context, params *lambda.ListEventSourceMappingsInput, _ ...func(*lambda.Options)) (*lambda.ListEventSourceMappingsOutput, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := aws.ToString(params.FunctionName) + "|" + aws.ToString(params.EventSourceArn)
	var items []lambdatypes.EventSourceMappingConfiguration
	if id, ok := m.esms[key]; ok {
		items = append(items, lambdatypes.EventSourceMappingConfiguration{
			UUID:           aws.String(id),
			EventSourceArn: params.EventSourceArn,
		})
	}
	return &lambda.ListEventSourceMappingsOutput{EventSourceMappings: items}, nil
}

func (m *statefulAWSMock) CreateEventSourceMapping(_ context.Context, params *lambda.CreateEventSourceMappingInput, _ ...func(*lambda.Options)) (*lambda.CreateEventSourceMappingOutput, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.createESMCalls++
	fnName := aws.ToString(params.FunctionName)
	if idx := strings.LastIndex(fnName, ":function:"); idx >= 0 {
		fnName = fnName[idx+len(":function:"):]
	}
	key := fnName + "|" + aws.ToString(params.EventSourceArn)
	id := "esm-1"
	m.esms[key] = id
	return &lambda.CreateEventSourceMappingOutput{UUID: aws.String(id)}, nil
}

// --- API Gateway v2 ---

func (m *statefulAWSMock) GetApis(_ context.Context, _ *apigatewayv2.GetApisInput, _ ...func(*apigatewayv2.Options)) (*apigatewayv2.GetApisOutput, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	items := make([]apigwtypes.Api, 0, len(m.apis))
	for _, api := range m.apis {
		items = append(items, api)
	}
	return &apigatewayv2.GetApisOutput{Items: items}, nil
}

func (m *statefulAWSMock) GetApi(_ context.Context, params *apigatewayv2.GetApiInput, _ ...func(*apigatewayv2.Options)) (*apigatewayv2.GetApiOutput, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	api, ok := m.apis[aws.ToString(params.ApiId)]
	if !ok {
		return nil, &apigwtypes.NotFoundException{Message: aws.String("api not found")}
	}
	return &apigatewayv2.GetApiOutput{
		ApiId:       api.ApiId,
		Name:        api.Name,
		ApiEndpoint: api.ApiEndpoint,
	}, nil
}

func (m *statefulAWSMock) CreateApi(_ context.Context, params *apigatewayv2.CreateApiInput, _ ...func(*apigatewayv2.Options)) (*apigatewayv2.CreateApiOutput, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.createAPICalls++
	apiID := fmt.Sprintf("api-%d", len(m.apis)+1)
	endpoint := m.syncBaseURL
	if endpoint == "" {
		endpoint = fmt.Sprintf("https://%s.execute-api.%s.amazonaws.com", apiID, m.region)
	}
	api := apigwtypes.Api{
		ApiId:        aws.String(apiID),
		Name:         params.Name,
		Description:  params.Description,
		ProtocolType: params.ProtocolType,
		ApiEndpoint:  aws.String(endpoint),
	}
	m.apis[apiID] = api
	return &apigatewayv2.CreateApiOutput{
		ApiId:       api.ApiId,
		Name:        api.Name,
		ApiEndpoint: api.ApiEndpoint,
	}, nil
}

func (m *statefulAWSMock) GetIntegrations(_ context.Context, params *apigatewayv2.GetIntegrationsInput, _ ...func(*apigatewayv2.Options)) (*apigatewayv2.GetIntegrationsOutput, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return &apigatewayv2.GetIntegrationsOutput{Items: m.integrations[aws.ToString(params.ApiId)]}, nil
}

func (m *statefulAWSMock) CreateIntegration(_ context.Context, params *apigatewayv2.CreateIntegrationInput, _ ...func(*apigatewayv2.Options)) (*apigatewayv2.CreateIntegrationOutput, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.createIntegrationCalls++
	apiID := aws.ToString(params.ApiId)
	intID := fmt.Sprintf("int-%d", len(m.integrations[apiID])+1)
	integ := apigwtypes.Integration{
		IntegrationId:        aws.String(intID),
		IntegrationType:      params.IntegrationType,
		IntegrationUri:       params.IntegrationUri,
		PayloadFormatVersion: params.PayloadFormatVersion,
	}
	m.integrations[apiID] = append(m.integrations[apiID], integ)
	return &apigatewayv2.CreateIntegrationOutput{IntegrationId: aws.String(intID)}, nil
}

func (m *statefulAWSMock) GetRoutes(_ context.Context, params *apigatewayv2.GetRoutesInput, _ ...func(*apigatewayv2.Options)) (*apigatewayv2.GetRoutesOutput, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return &apigatewayv2.GetRoutesOutput{Items: m.routes[aws.ToString(params.ApiId)]}, nil
}

func (m *statefulAWSMock) CreateRoute(_ context.Context, params *apigatewayv2.CreateRouteInput, _ ...func(*apigatewayv2.Options)) (*apigatewayv2.CreateRouteOutput, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.createRouteCalls++
	apiID := aws.ToString(params.ApiId)
	routeID := fmt.Sprintf("route-%d", len(m.routes[apiID])+1)
	m.routes[apiID] = append(m.routes[apiID], apigwtypes.Route{
		RouteId:  aws.String(routeID),
		RouteKey: params.RouteKey,
		Target:   params.Target,
	})
	return &apigatewayv2.CreateRouteOutput{RouteId: aws.String(routeID)}, nil
}

func (m *statefulAWSMock) GetStage(_ context.Context, params *apigatewayv2.GetStageInput, _ ...func(*apigatewayv2.Options)) (*apigatewayv2.GetStageOutput, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	apiID := aws.ToString(params.ApiId)
	stage := aws.ToString(params.StageName)
	if m.stages[apiID] == nil || !m.stages[apiID][stage] {
		return nil, &apigwtypes.NotFoundException{Message: aws.String("stage not found")}
	}
	return &apigatewayv2.GetStageOutput{StageName: aws.String(stage)}, nil
}

func (m *statefulAWSMock) CreateStage(_ context.Context, params *apigatewayv2.CreateStageInput, _ ...func(*apigatewayv2.Options)) (*apigatewayv2.CreateStageOutput, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.createStageCalls++
	apiID := aws.ToString(params.ApiId)
	stage := aws.ToString(params.StageName)
	if m.stages[apiID] == nil {
		m.stages[apiID] = make(map[string]bool)
	}
	m.stages[apiID][stage] = true
	return &apigatewayv2.CreateStageOutput{StageName: aws.String(stage)}, nil
}

// --- EventBridge ---

func (m *statefulAWSMock) DescribeRule(_ context.Context, params *eventbridge.DescribeRuleInput, _ ...func(*eventbridge.Options)) (*eventbridge.DescribeRuleOutput, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	name := aws.ToString(params.Name)
	state, ok := m.rules[name]
	if !ok {
		return nil, &ebtypes.ResourceNotFoundException{Message: aws.String("rule not found")}
	}
	return &eventbridge.DescribeRuleOutput{
		Name:  aws.String(name),
		State: state,
		Arn:   aws.String(fmt.Sprintf("arn:aws:events:%s:%s:rule/%s", m.region, m.accountID, name)),
	}, nil
}

func (m *statefulAWSMock) PutRule(_ context.Context, params *eventbridge.PutRuleInput, _ ...func(*eventbridge.Options)) (*eventbridge.PutRuleOutput, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	name := aws.ToString(params.Name)
	m.rules[name] = params.State
	m.ruleExprs[name] = aws.ToString(params.ScheduleExpression)
	return &eventbridge.PutRuleOutput{
		RuleArn: aws.String(fmt.Sprintf("arn:aws:events:%s:%s:rule/%s", m.region, m.accountID, name)),
	}, nil
}

func (m *statefulAWSMock) PutTargets(_ context.Context, params *eventbridge.PutTargetsInput, _ ...func(*eventbridge.Options)) (*eventbridge.PutTargetsOutput, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ruleTargets[aws.ToString(params.Rule)] = params.Targets
	return &eventbridge.PutTargetsOutput{FailedEntryCount: 0}, nil
}

// ---------------------------------------------------------------------------
// Test helpers
// ---------------------------------------------------------------------------

func sampleAWSMGAndUF(region string) (*MGConfig, *UFConfig) {
	mg := &MGConfig{
		Name: "aws_prod",
		Cloud: CloudBlockConfig{
			Provider:     CloudProviderAWS,
			AWSRegion:    region,
			AWSAccountID: "123456789012",
		},
		ImageVersion: "v1.2.0",
		APIGateway: APIGatewayConfig{
			Name:           "mg-http-api",
			Description:    "MotherGoose HTTP API",
			ServiceAccount: "mg-role",
		},
		FastAPIApp: ServerlessContainerConfig{
			Name:             "mg-fastapi",
			Image:            "ghcr.io/polar-team/mothergoose:v1.2.0",
			Memory:           512,
			Cores:            1,
			ExecutionTimeout: "60s",
			ServiceAccount:   "mg-role",
			Environment: map[string]string{
				"MOTHERGOOSE_LOG_LEVEL": "DEBUG",
			},
		},
		CeleryWorkers: CeleryWorkersConfig{
			Memory:           1024,
			Cores:            2,
			ExecutionTimeout: "300s",
		},
		GitSyncTrigger: GitSyncTriggerConfig{
			Schedule:       "*/5 * * * *",
			ServiceAccount: "mg-role",
		},
		Queues: MotherGooseQueuesConfig{
			TaskQueue: QueueConfig{
				Name:              "mg-tasks",
				VisibilityTimeout: 60,
				MessageRetention:  86400,
			},
			DLQ: QueueConfig{
				Name:             "mg-tasks-dlq",
				MessageRetention: 604800,
			},
		},
		Database: DatabaseConfig{
			Name:           "pg",
			Type:           "dynamodb",
			ServerlessMode: true,
		},
		Storage: StorageConfig{
			BucketName: "pg-unified-storage",
			Region:     region,
		},
		ServiceAccounts: []ServiceAccountConfig{
			{
				Name:        "mg-role",
				Description: "MotherGoose execution role",
				Roles:       []string{"AmazonDynamoDBReadOnlyAccess", "ydb.editor"},
			},
		},
	}

	uf := &UFConfig{
		Name:           "aws_prod",
		MotherGooseRef: "aws_prod",
		Cloud:          mg.Cloud,
		Workers: ServerlessContainerConfig{
			Name:             "uf-workers",
			Memory:           512,
			ExecutionTimeout: "180s",
			ServiceAccount:   "uf-role",
		},
		ServiceAccount: ServiceAccountConfig{
			Name:        "uf-role",
			Description: "UglyFox execution role",
		},
	}

	return mg, uf
}

// ---------------------------------------------------------------------------
// Unit tests
// ---------------------------------------------------------------------------

func TestAWSClient_DeployBackendInfrastructure_FullFlow(t *testing.T) {
	syncHits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/internal/sync-git" {
			syncHits++
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	for _, region := range []string{"us-east-1", "eu-west-1"} {
		t.Run("region_"+region, func(t *testing.T) {
			syncHits = 0
			mock := newStatefulAWSMock(region, srv.URL)
			client := mock.newClient(srv.Client())
			mg, uf := sampleAWSMGAndUF(region)

			if err := client.DeployBackendInfrastructure(context.Background(), mg, uf); err != nil {
				t.Fatalf("DeployBackendInfrastructure failed: %v", err)
			}

			// 1. IAM roles
			if _, ok := mock.roles["mg-role"]; !ok {
				t.Error("expected mg-role to be created")
			}
			if _, ok := mock.roles["uf-role"]; !ok {
				t.Error("expected uf-role to be created")
			}
			// Non-AWS dotted role "ydb.editor" must be filtered out while valid AWS policy is attached
			foundManaged := false
			for _, p := range mock.rolePolicies["mg-role"] {
				if strings.Contains(p, "ydb.editor") {
					t.Errorf("unexpected YC role attached as AWS policy: %s", p)
				}
				if p == "arn:aws:iam::aws:policy/AmazonDynamoDBReadOnlyAccess" {
					foundManaged = true
				}
			}
			if !foundManaged {
				t.Error("expected AmazonDynamoDBReadOnlyAccess policy attachment")
			}

			// 2. DynamoDB tables (all 6 Polar Gosling tables)
			for _, tbl := range polarGoslingDynamoTables {
				full := "pg_" + tbl.Name
				if _, ok := mock.tables[full]; !ok {
					t.Errorf("missing DynamoDB table %q", full)
				}
			}

			// 3. S3 bucket LocationConstraint, public access block, and SSE encryption
			loc, ok := mock.buckets["pg-unified-storage"]
			if !ok {
				t.Fatal("expected S3 bucket pg-unified-storage to be created")
			}
			if region == "us-east-1" && loc != "" {
				t.Errorf("expected empty LocationConstraint in us-east-1, got %q", loc)
			}
			if region == "eu-west-1" && loc != "eu-west-1" {
				t.Errorf("expected LocationConstraint 'eu-west-1', got %q", loc)
			}
			if !mock.publicBlock["pg-unified-storage"] {
				t.Error("expected S3 BlockPublicAccess to be enabled")
			}
			if !mock.encrypted["pg-unified-storage"] {
				t.Error("expected S3 server-side encryption to be enabled")
			}

			// 4. SQS DLQ + TaskQueue with ARN-based RedrivePolicy
			tqURL := mock.queues["mg-tasks"]
			if tqURL == "" {
				t.Fatal("expected mg-tasks queue to be created")
			}
			redrive := mock.queueAttrs[tqURL]["RedrivePolicy"]
			expectedDLQARN := fmt.Sprintf("arn:aws:sqs:%s:123456789012:mg-tasks-dlq", region)
			if !strings.Contains(redrive, expectedDLQARN) {
				t.Errorf("expected RedrivePolicy to reference DLQ ARN %q, got %q", expectedDLQARN, redrive)
			}

			// 5. ECR repositories & image rewriting from GHCR to ECR
			if !isECRImageURI(mg.FastAPIApp.Image) {
				t.Errorf("expected FastAPIApp.Image rewritten to ECR URI, got %q", mg.FastAPIApp.Image)
			}
			if !isECRImageURI(uf.Workers.Image) {
				t.Errorf("expected uf.Workers.Image rewritten to ECR URI, got %q", uf.Workers.Image)
			}
			if len(mock.pushedImages) != 2 {
				t.Errorf("expected 2 images pushed to ECR, got %d", len(mock.pushedImages))
			}

			// 6 & 7. Lambda functions + environment defaults + SQS EventSourceMapping
			for _, fnName := range []string{"mg-fastapi", "mg-fastapi-celery", "uf-workers"} {
				if _, ok := mock.functions[fnName]; !ok {
					t.Errorf("expected Lambda function %q to be deployed", fnName)
				}
			}
			mgEnv := mock.functions["mg-fastapi"].Environment.Variables
			if mgEnv["MOTHERGOOSE_DB_BACKEND"] != "dynamodb" {
				t.Errorf("expected MOTHERGOOSE_DB_BACKEND=dynamodb, got %q", mgEnv["MOTHERGOOSE_DB_BACKEND"])
			}
			if mgEnv["MOTHERGOOSE_DYNAMODB_TABLE_PREFIX"] != "pg" {
				t.Errorf("expected MOTHERGOOSE_DYNAMODB_TABLE_PREFIX=pg, got %q", mgEnv["MOTHERGOOSE_DYNAMODB_TABLE_PREFIX"])
			}
			if mgEnv["MOTHERGOOSE_S3_BUCKET"] != "pg-unified-storage" {
				t.Errorf("expected MOTHERGOOSE_S3_BUCKET=pg-unified-storage, got %q", mgEnv["MOTHERGOOSE_S3_BUCKET"])
			}
			if mgEnv["MOTHERGOOSE_LOG_LEVEL"] != "DEBUG" {
				t.Errorf("expected user env override MOTHERGOOSE_LOG_LEVEL=DEBUG preserved, got %q", mgEnv["MOTHERGOOSE_LOG_LEVEL"])
			}
			if len(mock.esms) != 1 {
				t.Errorf("expected 1 SQS EventSourceMapping for Celery worker, got %d", len(mock.esms))
			}

			// 8. API Gateway v2 HTTP API + Lambda permission
			if client.APIGatewayURL() != srv.URL {
				t.Errorf("expected APIGatewayURL %q, got %q", srv.URL, client.APIGatewayURL())
			}
			if !mock.permissions["mg-fastapi"]["AllowAPIGatewayInvoke"] {
				t.Error("expected AllowAPIGatewayInvoke permission on mg-fastapi")
			}

			// 9. EventBridge git-sync rule + Lambda permission
			if expr := mock.ruleExprs["aws_prod-git-sync"]; expr != "cron(0/5 * * * ? *)" {
				t.Errorf("expected EventBridge schedule 'cron(0/5 * * * ? *)', got %q", expr)
			}
			if !mock.permissions["mg-fastapi"]["AllowEventBridgeGitSync"] {
				t.Error("expected AllowEventBridgeGitSync permission on mg-fastapi")
			}
			if len(mock.ruleTargets["aws_prod-git-sync"]) != 1 {
				t.Errorf("expected 1 target on aws_prod-git-sync rule")
			}

			// 10. Initial Git sync HTTP POST
			if syncHits != 1 {
				t.Errorf("expected 1 POST /internal/sync-git call, got %d", syncHits)
			}
		})
	}
}

func TestAWSClient_DeployBackendInfrastructure_IdempotentSecondDeploy(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()

	mock := newStatefulAWSMock("us-east-1", srv.URL)
	client := mock.newClient(srv.Client())
	mg, uf := sampleAWSMGAndUF("us-east-1")

	if err := client.DeployBackendInfrastructure(context.Background(), mg, uf); err != nil {
		t.Fatalf("first deploy failed: %v", err)
	}
	if mock.totalCreateCalls() == 0 {
		t.Fatal("expected first deploy to create resources")
	}

	mock.resetCreateCounters()

	if err := client.DeployBackendInfrastructure(context.Background(), mg, uf); err != nil {
		t.Fatalf("second deploy failed: %v", err)
	}
	if got := mock.totalCreateCalls(); got != 0 {
		t.Fatalf("expected second deploy to perform 0 Create* calls, got %d", got)
	}
	if mock.updateFunctionCalls != 3 {
		t.Errorf("expected 3 Lambda code updates on second deploy (mg-fastapi, mg-fastapi-celery, uf-workers), got %d", mock.updateFunctionCalls)
	}
}

func TestAWSClient_DeployBackendInfrastructure_IAMPropagationRetry(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()

	mock := newStatefulAWSMock("us-east-1", srv.URL)
	mock.failIAMPropagationAttempts = 2
	client := mock.newClient(srv.Client())
	mg, uf := sampleAWSMGAndUF("us-east-1")

	if err := client.DeployBackendInfrastructure(context.Background(), mg, uf); err != nil {
		t.Fatalf("expected IAM propagation retry to succeed, got: %v", err)
	}
}

func TestAWSClient_DeployBackendInfrastructure_FailFastAndNilSafety(t *testing.T) {
	mock := newStatefulAWSMock("us-east-1", "")
	client := mock.newClient(http.DefaultClient)

	if err := client.DeployBackendInfrastructure(context.Background(), nil, nil); err == nil {
		t.Fatal("expected error for nil MGConfig")
	}

	mock.failStep = "dynamodb"
	mg, _ := sampleAWSMGAndUF("us-east-1")
	err := client.DeployBackendInfrastructure(context.Background(), mg, nil)
	if err == nil || !strings.Contains(err.Error(), "injected DynamoDB error") {
		t.Fatalf("expected fail-fast DynamoDB error, got: %v", err)
	}
	if mock.createBucketCalls != 0 {
		t.Errorf("expected S3 step not to run after DynamoDB failure, got %d bucket creates", mock.createBucketCalls)
	}
}

func TestAWSClient_GetStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()

	mock := newStatefulAWSMock("us-east-1", srv.URL)
	client := mock.newClient(srv.Client())
	mg, uf := sampleAWSMGAndUF("us-east-1")

	if err := client.DeployBackendInfrastructure(context.Background(), mg, uf); err != nil {
		t.Fatalf("deploy failed: %v", err)
	}

	ctx := context.Background()
	cases := []struct {
		id   string
		want string
	}{
		{"lambda:mg-fastapi", "Active"},
		{"arn:aws:lambda:us-east-1:123456789012:function:mg-fastapi", "Active"},
		{"dynamodb:pg_runners", "ACTIVE"},
		{"arn:aws:dynamodb:us-east-1:123456789012:table/pg_runners", "ACTIVE"},
		{"s3:pg-unified-storage", "ACTIVE"},
		{"arn:aws:s3:::pg-unified-storage", "ACTIVE"},
		{"sqs:mg-tasks", "ACTIVE"},
		{"arn:aws:sqs:us-east-1:123456789012:mg-tasks", "ACTIVE"},
		{"apigateway:mg-http-api", "ACTIVE"},
		{"rule:aws_prod-git-sync", "ENABLED"},
		{"arn:aws:events:us-east-1:123456789012:rule/aws_prod-git-sync", "ENABLED"},
		{"ecr:aws_prod/mothergoose", "ACTIVE"},
		{"arn:aws:ecr:us-east-1:123456789012:repository/aws_prod/mothergoose", "ACTIVE"},
		{"iam:mg-role", "ACTIVE"},
		{"arn:aws:iam::123456789012:role/mg-role", "ACTIVE"},
		{"mg-fastapi", "Active"},
		{"pg_runners", "ACTIVE"},
	}

	for _, tc := range cases {
		got, err := client.GetStatus(ctx, tc.id)
		if err != nil {
			t.Errorf("GetStatus(%q) unexpected error: %v", tc.id, err)
			continue
		}
		if got != tc.want {
			t.Errorf("GetStatus(%q) = %q, want %q", tc.id, got, tc.want)
		}
	}

	if _, err := client.GetStatus(ctx, ""); err == nil {
		t.Error("expected error for empty resourceID")
	}
	if _, err := client.GetStatus(ctx, "nonexistent-resource"); err == nil {
		t.Error("expected error for nonexistent resource")
	}
}

func TestToEventBridgeSchedule(t *testing.T) {
	cases := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{"*/5 * * * *", "cron(0/5 * * * ? *)", false},
		{"0 2 * * 0", "cron(0 2 ? * 1 *)", false},
		{"30 4 1 * *", "cron(30 4 1 * ? *)", false},
		{"rate(5 minutes)", "rate(5 minutes)", false},
		{"cron(0/10 * * * ? *)", "cron(0/10 * * * ? *)", false},
		{"", "", true},
		{"* * *", "", true},
	}

	for _, tc := range cases {
		got, err := toEventBridgeSchedule(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("toEventBridgeSchedule(%q) expected error, got %q", tc.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("toEventBridgeSchedule(%q) unexpected error: %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("toEventBridgeSchedule(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// Feature: gitops-runner-orchestration, Property 49 (AWS): Deploy Idempotency
// Calling AWSClient.DeployBackendInfrastructure twice with any valid MGConfig/UFConfig
// creates zero duplicate AWS resources on the second invocation.
func TestAWSClientDeployIdempotencyProperty(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()

	properties := gopter.NewProperties(nil)

	properties.Property(
		"second AWS deploy with identical config creates zero new cloud resources",
		prop.ForAll(
			func(regionIdx, numSAs int, hasUF, hasQueues, hasTrigger bool) bool {
				regions := []string{"us-east-1", "us-west-2", "eu-west-1"}
				region := regions[regionIdx%len(regions)]

				mock := newStatefulAWSMock(region, srv.URL)
				client := mock.newClient(srv.Client())

				mg, uf := sampleAWSMGAndUF(region)
				mg.ServiceAccounts = nil
				for i := 0; i < numSAs; i++ {
					mg.ServiceAccounts = append(mg.ServiceAccounts, ServiceAccountConfig{
						Name: fmt.Sprintf("sa-%d", i),
					})
				}
				if !hasQueues {
					mg.Queues = MotherGooseQueuesConfig{}
				}
				if !hasTrigger {
					mg.GitSyncTrigger = GitSyncTriggerConfig{}
				}
				if !hasUF {
					uf = nil
				}

				if err := client.DeployBackendInfrastructure(context.Background(), mg, uf); err != nil {
					t.Logf("first AWS deploy failed: %v", err)
					return false
				}

				mock.resetCreateCounters()

				if err := client.DeployBackendInfrastructure(context.Background(), mg, uf); err != nil {
					t.Logf("second AWS deploy failed: %v", err)
					return false
				}

				if creates := mock.totalCreateCalls(); creates != 0 {
					t.Logf("second AWS deploy issued %d Create* calls", creates)
					return false
				}
				return true
			},
			gen.IntRange(0, 2),
			gen.IntRange(0, 3),
			gen.Bool(),
			gen.Bool(),
			gen.Bool(),
		),
	)

	properties.TestingRun(t, gopter.ConsoleReporter(false))
}
