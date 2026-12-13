package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

func ec2VerifyAddressOwnership(address any, allocationID, operation string) error {
	manager, okManager := Ec2Tag(address, "mj:managed-by")
	op, okOp := Ec2Tag(address, "mj:operation")
	if !okManager || manager != ec2Manager || !okOp || op != operation {
		return fmt.Errorf("saved Elastic IP allocation %s exists without expected ownership tags; restore its tags before continuing", allocationID)
	}
	return nil
}
func ec2VerifyAddressAssociation(address any, expectedInstanceID string) error {
	association, associated := ValueString(ValueMember(address, "AssociationId"))
	instance, _ := ValueString(ValueMember(address, "InstanceId"))
	if associated && association != "" && (expectedInstanceID == "" || instance != expectedInstanceID) {
		return fmt.Errorf("EC2 address association %s belongs to unexpected instance %q", association, instance)
	}
	return nil
}

func ec2ReconcileAddressLocked(cloud *Ec2Cloud, record *Ec2Record, root string, requireIP bool) (string, string, error) {
	request := Ec2Object("Filters", Ec2ManagedFilters(&record.Operation))
	if record.EipAllocationID != nil {
		request = Ec2Object("AllocationIds", []any{*record.EipAllocationID})
	}
	result, err := cloud.Ec2("describe-addresses", request)
	if err != nil {
		return "", "", err
	}
	addresses, err := RequiredArray(ValueMember(result, "Addresses"), "AWS returned no Addresses")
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
	id, err := RequiredString(ValueMember(addresses[0], "AllocationId"), "AWS returned no Elastic IP allocation ID")
	if err != nil {
		return "", "", err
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
	ip, _ := ValueString(ValueMember(addresses[0], "PublicIp"))
	if requireIP {
		ip, err = RequiredString(ValueMember(addresses[0], "PublicIp"), "AWS returned no Elastic IP address")
		if err != nil {
			return "", "", err
		}
		if ip == "" {
			return "", "", errors.New("AWS returned no Elastic IP address")
		}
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
	answer, err := cloud.Ec2("allocate-address", Ec2Object("Domain", "vpc", "TagSpecifications", []any{Ec2Tags(record, "elastic-ip")}))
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
	id, err = RequiredString(ValueMember(answer, "AllocationId"), "AWS returned no Elastic IP allocation ID")
	if err != nil {
		return "", "", err
	}
	ip, err = RequiredString(ValueMember(answer, "PublicIp"), "AWS returned no Elastic IP address")
	if err != nil {
		return "", "", err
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
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		answer, err := cloud.Ec2("describe-addresses", Ec2Object("Filters", Ec2ManagedFilters(&operation)))
		var addresses []any
		if err != nil && !Ec2AwsErrorCode(err, "InvalidAllocationID.NotFound") {
			return err
		}
		if err == nil {
			addresses, err = RequiredArray(ValueMember(answer, "Addresses"), "AWS returned no Addresses")
			if err != nil {
				return err
			}
		}
		if knownAllocationID != nil && *knownAllocationID != "" {
			present := false
			for _, address := range addresses {
				id, _ := ValueString(ValueMember(address, "AllocationId"))
				if id == *knownAllocationID {
					present = true
					break
				}
			}
			if !present {
				result, err := cloud.Ec2("describe-addresses", Ec2Object("AllocationIds", []any{*knownAllocationID}))
				if err != nil && !Ec2AwsErrorCode(err, "InvalidAllocationID.NotFound") {
					return err
				}
				if err == nil {
					found, err := RequiredArray(ValueMember(result, "Addresses"), "AWS returned no Addresses")
					if err != nil {
						return err
					}
					addresses = append(addresses, found...)
				}
			}
		}
		if len(addresses) == 0 {
			return nil
		}
		for _, address := range addresses {
			id, err := RequiredString(ValueMember(address, "AllocationId"), "EC2 address missing allocation ID")
			if err != nil || id == "" {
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
			allocation, err := RequiredString(ValueMember(address, "AllocationId"), "EC2 address missing allocation ID")
			if err != nil || allocation == "" {
				return errors.New("EC2 address missing allocation ID")
			}
			if association, ok := ValueString(ValueMember(address, "AssociationId")); ok && association != "" {
				_, err = cloud.Ec2("disassociate-address", Ec2Object("AssociationId", association))
				if err != nil && !Ec2AwsErrorCode(err, "InvalidAssociationID.NotFound") {
					return err
				}
			}
			_, err = cloud.Ec2("release-address", Ec2Object("AllocationId", allocation))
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
