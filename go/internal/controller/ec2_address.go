package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// Ec2AllocateAddressLocked reconciles the operation's address before any
// non-idempotent allocation. The caller holds the target lock.
func Ec2AllocateAddressLocked(cloud *Ec2Cloud, record *Ec2Record, root string) (string, string, error) {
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
		if record.EipAllocationID != nil {
			return "", "", l10n.Errorf("saved Elastic IP allocation %s is not visible; retry later", *record.EipAllocationID)
		}
		if record.EipAllocationPending {
			return "", "", l10n.Errorf("Elastic IP allocation outcome is uncertain for operation %s; inspect AWS before cleanup", record.Operation)
		}
		record.EipAllocationPending = true
		if err := record.Save(root); err != nil {
			return "", "", err
		}
		address, err := cloud.Ec2("allocate-address", Ec2Object("Domain", "vpc", "TagSpecifications", []any{Ec2Tags(record, "elastic-ip")}))
		if err != nil {
			return "", "", err
		}
		addresses = []any{address}
	}
	allocation, err := RequiredString(ValueMember(addresses[0], "AllocationId"), "AWS returned no Elastic IP allocation ID")
	if err != nil {
		return "", "", err
	}
	if record.EipAllocationID != nil && allocation != *record.EipAllocationID {
		return "", "", l10n.Errorf("saved Elastic IP allocation %s is not visible; retry later", *record.EipAllocationID)
	}
	ip, err := RequiredString(ValueMember(addresses[0], "PublicIp"), "AWS returned no Elastic IP address")
	if err != nil {
		return "", "", err
	}
	record.EipAllocationID = &allocation
	record.PublicIP = &ip
	record.EipAllocationPending = false
	if err := record.Save(root); err != nil {
		return "", "", err
	}
	return allocation, ip, nil
}

// ReleaseEc2OperationEIPs releases only addresses still owned by this operation.
// Ownership is checked again after an InUse response because associations can change.
func ReleaseEc2OperationEIPs(ctx context.Context, cloud *Ec2Cloud, operation, expectedInstanceID string) error {
	cloud = cloud.withContext(ctx)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		answer, err := cloud.Ec2("describe-addresses", Ec2Object("Filters", Ec2ManagedFilters(&operation)))
		if Ec2AwsErrorCode(err, "InvalidAllocationID.NotFound") {
			return nil
		}
		if err != nil {
			return err
		}
		addresses, err := RequiredArray(ValueMember(answer, "Addresses"), "AWS returned no Addresses")
		if err != nil {
			return err
		}
		if len(addresses) == 0 {
			return nil
		}
		for _, address := range addresses {
			association, associated := ValueString(ValueMember(address, "AssociationId"))
			instance, _ := ValueString(ValueMember(address, "InstanceId"))
			if associated && association != "" && (expectedInstanceID == "" || instance != expectedInstanceID) {
				return fmt.Errorf("EC2 address association %s belongs to unexpected instance %q", association, instance)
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
