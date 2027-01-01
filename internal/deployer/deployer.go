package deployer

import (
	"context"
	"fmt"
)

// Deployer is the main deployer for ecosystem infrastructure (MotherGoose, UglyFox, databases).
// Note: Individual runner deployment is handled by MotherGoose using OpenTofu, not by Gosling CLI.
type Deployer struct {
	awsClient    *AWSClient
	yandexClient *YandexCloudClient

	// Optional overrides used for testing or custom CloudDeployer injection.
	awsOverride    CloudDeployer
	yandexOverride CloudDeployer
}

// NewDeployer creates a new deployer instance.
func NewDeployer(_ context.Context) (*Deployer, error) {
	return &Deployer{}, nil
}

// NewDeployerWithClients creates a Deployer with pre-configured CloudDeployer implementations.
func NewDeployerWithClients(awsDeployer, yandexDeployer CloudDeployer) *Deployer {
	return &Deployer{
		awsOverride:    awsDeployer,
		yandexOverride: yandexDeployer,
	}
}

// DeployBackendInfrastructure deploys the backend infrastructure (MotherGoose, UglyFox, databases).
// The cloud provider is determined from mgCfg.Cloud.Provider — no separate provider parameter needed.
func (d *Deployer) DeployBackendInfrastructure(ctx context.Context, mgCfg *MGConfig, ufCfg *UFConfig) error {
	if mgCfg == nil {
		return fmt.Errorf("mothergoose config must not be nil")
	}

	deployer, err := d.clientForConfig(ctx, mgCfg)
	if err != nil {
		return err
	}
	return deployer.DeployBackendInfrastructure(ctx, mgCfg, ufCfg)
}

// GetBackendStatus retrieves the status of a backend infrastructure resource using the cloud
// configuration from mgCfg.
func (d *Deployer) GetBackendStatus(ctx context.Context, mgCfg *MGConfig, resourceID string) (string, error) {
	if mgCfg == nil {
		return "", fmt.Errorf("mothergoose config must not be nil")
	}

	deployer, err := d.clientForConfig(ctx, mgCfg)
	if err != nil {
		return "", err
	}
	return deployer.GetStatus(ctx, resourceID)
}

func (d *Deployer) clientForConfig(ctx context.Context, mgCfg *MGConfig) (CloudDeployer, error) {
	switch mgCfg.Cloud.Provider {
	case CloudProviderAWS:
		if d.awsOverride != nil {
			return d.awsOverride, nil
		}
		if d.awsClient == nil || d.awsClient.Region() != mgCfg.Cloud.AWSRegion {
			client, err := NewAWSClient(ctx, mgCfg.Cloud.AWSRegion)
			if err != nil {
				return nil, fmt.Errorf("failed to create AWS client: %w", err)
			}
			d.awsClient = client
		}
		return d.awsClient, nil

	case CloudProviderYandex:
		if d.yandexOverride != nil {
			return d.yandexOverride, nil
		}
		if d.yandexClient == nil ||
			d.yandexClient.FolderID() != mgCfg.Cloud.YCFolderID ||
			d.yandexClient.CloudID() != mgCfg.Cloud.YCCloudID {
			client, err := NewYandexCloudClient(ctx, mgCfg.Cloud.YCFolderID, mgCfg.Cloud.YCCloudID)
			if err != nil {
				return nil, fmt.Errorf("failed to create Yandex Cloud client: %w", err)
			}
			d.yandexClient = client
		}
		return d.yandexClient, nil

	default:
		return nil, fmt.Errorf("unsupported cloud provider: %s", mgCfg.Cloud.Provider)
	}
}
