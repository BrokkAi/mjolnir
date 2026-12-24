package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"
)

func ec2VerifyAddressOwnership(address types.Address, allocationID, operation string) error {
	manager, okManager := Ec2Tag(address.Tags, "mj:managed-by")
	op, okOp := Ec2Tag(address.Tags, "mj:operation")
	if !okManager || manager != ec2Manager || !okOp || op != operation {
		return fmt.Errorf("saved Elastic IP allocation %s exists without expected ownership tags; restore its tags before continuing", allocationID)
	}
	return nil
}
func ec2VerifyAddressAssociation(address types.Address, expectedInstanceID string) error {
	association := aws.ToString(address.AssociationId)
	instance := aws.ToString(address.InstanceId)
	if association != "" && (expectedInstanceID == "" || instance != expectedInstanceID) {
		return fmt.Errorf("EC2 address association %s belongs to unexpected instance %q", association, instance)
	}
	return nil
}

func ec2DescribeAddresses(ctx context.Context, client *ec2.Client, input *ec2.DescribeAddressesInput) ([]types.Address, error) {
	result, err := client.DescribeAddresses(ctx, input)
	if err != nil {
		return nil, err
	}
	if result.Addresses == nil {
		return nil, errors.New("EC2 DescribeAddresses response is missing the address set")
	}
	return result.Addresses, nil
}

func ec2ReconcileAddressLocked(cloud *Ec2Cloud, record *Ec2Record, root string, requireIP bool) (string, string, error) {
	clients, err := cloud.clients(cloud.ctx)
	if err != nil {
		return "", "", err
	}
	request := &ec2.DescribeAddressesInput{Filters: Ec2ManagedFilters(&record.Operation)}
	if record.EipAllocationID != nil {
		request = &ec2.DescribeAddressesInput{AllocationIds: []string{*record.EipAllocationID}}
	}
	addresses, err := ec2DescribeAddresses(cloud.ctx, clients.ec2, request)
	if err != nil {
		return "", "", err
	}
	if len(addresses) > 1 {
		return "", "", l10n.Errorf("operation %s owns more than one Elastic IP; inspect its AWS tags", record.Operation)
	}
	if len(addresses) == 0 {
		if record.EipAllocationID != nil && (!requireIP || record.PublicIP != nil) {
			if record.EipAllocationPending {
				record.EipAllocationPending = false
				if err := record.Save(root); err != nil {
					return "", "", err
				}
			}
			ip := ""
			if record.PublicIP != nil {
				ip = *record.PublicIP
			}
			return *record.EipAllocationID, ip, nil
		}
		if record.EipAllocationID != nil {
			return "", "", fmt.Errorf("%w: %s", ErrEc2ProvisionUncertainEmpty, l10n.F("saved Elastic IP allocation %s is not visible; retry later", *record.EipAllocationID))
		}
		return "", "", ErrEc2ProvisionUncertainEmpty
	}
	id := aws.ToString(addresses[0].AllocationId)
	if id == "" {
		return "", "", errors.New("AWS returned no Elastic IP allocation ID")
	}
	if record.EipAllocationID != nil && *record.EipAllocationID != id {
		return "", "", l10n.Errorf("saved Elastic IP allocation %s is not visible; retry later", *record.EipAllocationID)
	}
	if record.EipAllocationID != nil {
		if err := ec2VerifyAddressOwnership(addresses[0], id, record.Operation); err != nil {
			return "", "", err
		}
	}
	if requireIP {
		instanceID := ""
		if record.InstanceID != nil {
			instanceID = *record.InstanceID
		}
		if err := ec2VerifyAddressAssociation(addresses[0], instanceID); err != nil {
			return "", "", err
		}
	}
	ip := aws.ToString(addresses[0].PublicIp)
	if requireIP && ip == "" {
		return "", "", errors.New("AWS returned no Elastic IP address")
	}
	record.EipAllocationID = &id
	if ip != "" {
		record.PublicIP = &ip
	}
	record.EipAllocationPending = false
	if err := record.Save(root); err != nil {
		return "", "", err
	}
	return id, ip, nil
}

func isEc2AddressLimitExceeded(err error) bool {
	var api smithy.APIError
	if errors.As(err, &api) {
		return api.ErrorCode() == "AddressLimitExceeded"
	}
	return err != nil && strings.Contains(err.Error(), "(AddressLimitExceeded) when calling AllocateAddress")
}

// Ec2AllocateAddressLocked reconciles before non-idempotent allocation. The caller holds the target lock.
func Ec2AllocateAddressLocked(cloud *Ec2Cloud, record *Ec2Record, root string) (string, string, error) {
	id, ip, err := ec2ReconcileAddressLocked(cloud, record, root, true)
	if err == nil {
		return id, ip, nil
	}
	if !errors.Is(err, ErrEc2ProvisionUncertainEmpty) || record.EipAllocationPending || record.EipAllocationID != nil {
		return "", "", err
	}
	record.EipAllocationPending = true
	if err := record.Save(root); err != nil {
		return "", "", err
	}
	clients, err := cloud.clients(cloud.ctx)
	if err != nil {
		return "", "", err
	}
	answer, err := clients.ec2.AllocateAddress(cloud.ctx, &ec2.AllocateAddressInput{Domain: types.DomainTypeVpc, TagSpecifications: []types.TagSpecification{Ec2Tags(record, types.ResourceTypeElasticIp)}}, func(o *ec2.Options) { o.RetryMaxAttempts = 1 })
	if err != nil {
		if ec2DefinitiveAddressAllocationRejection(err) {
			record.EipAllocationPending = false
			if saveErr := record.Save(root); saveErr != nil {
				return "", "", saveErr
			}
			return "", "", ec2PostLaunchFailure(err)
		}
		return "", "", err
	}
	id = aws.ToString(answer.AllocationId)
	if id == "" {
		return "", "", errors.New("AWS returned no Elastic IP allocation ID")
	}
	ip = aws.ToString(answer.PublicIp)
	if ip == "" {
		return "", "", errors.New("AWS returned no Elastic IP address")
	}
	record.EipAllocationID = &id
	record.PublicIP = &ip
	record.EipAllocationPending = false
	if err := record.Save(root); err != nil {
		return "", "", err
	}
	return id, ip, nil
}

// ReleaseEc2OperationEIPs releases only addresses still owned by this operation.
// Ownership is checked again after an InUse response because associations can change.
func ReleaseEc2OperationEIPs(ctx context.Context, cloud *Ec2Cloud, operation, expectedInstanceID string) error {
	return ReleaseEc2OperationEIPsForAllocation(ctx, cloud, operation, expectedInstanceID, nil)
}

func ReleaseEc2OperationEIPsForAllocation(ctx context.Context, cloud *Ec2Cloud, operation, expectedInstanceID string, knownAllocationID *string) error {
	cloud = cloud.withContext(ctx)
	clients, err := cloud.clients(cloud.ctx)
	if err != nil {
		return err
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		addresses, err := ec2DescribeAddresses(ctx, clients.ec2, &ec2.DescribeAddressesInput{Filters: Ec2ManagedFilters(&operation)})
		if err != nil && !Ec2AwsErrorCode(err, "InvalidAllocationID.NotFound") {
			return err
		}
		if knownAllocationID != nil && *knownAllocationID != "" {
			present := false
			for _, address := range addresses {
				if aws.ToString(address.AllocationId) == *knownAllocationID {
					present = true
					break
				}
			}
			if !present {
				result, err := ec2DescribeAddresses(ctx, clients.ec2, &ec2.DescribeAddressesInput{AllocationIds: []string{*knownAllocationID}})
				if err != nil && !Ec2AwsErrorCode(err, "InvalidAllocationID.NotFound") {
					return err
				}
				if err == nil {
					for _, address := range result {
						if aws.ToString(address.AllocationId) != *knownAllocationID {
							return errors.New("EC2 returned an unexpected allocation ID")
						}
					}
					addresses = append(addresses, result...)
				}
			}
		}
		if len(addresses) == 0 {
			return nil
		}
		for _, address := range addresses {
			id := aws.ToString(address.AllocationId)
			if id == "" {
				return errors.New("EC2 address missing allocation ID")
			}
			if err := ec2VerifyAddressOwnership(address, id, operation); err != nil {
				return err
			}
			if err := ec2VerifyAddressAssociation(address, expectedInstanceID); err != nil {
				return err
			}
		}
		retry := false
		for _, address := range addresses {
			allocation := aws.ToString(address.AllocationId)
			if allocation == "" {
				return errors.New("EC2 address missing allocation ID")
			}
			if association := aws.ToString(address.AssociationId); association != "" {
				_, err = clients.ec2.DisassociateAddress(ctx, &ec2.DisassociateAddressInput{AssociationId: aws.String(association)})
				if err != nil && !Ec2AwsErrorCode(err, "InvalidAssociationID.NotFound") {
					return err
				}
			}
			_, err = clients.ec2.ReleaseAddress(ctx, &ec2.ReleaseAddressInput{AllocationId: aws.String(allocation)})
			if Ec2AwsErrorCode(err, "InvalidIPAddress.InUse") {
				retry = true
				break
			}
			if err != nil && !Ec2AwsErrorCode(err, "InvalidAllocationID.NotFound") {
				return err
			}
		}
		if !retry {
			return nil
		}
		timer := time.NewTimer(time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}
