package onboarding

import (
	"context"
	"fmt"

	dbmodels "github.com/DIMO-Network/oracle-example/internal/db/models"
	"github.com/ethereum/go-ethereum/common"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
)

// IsBoundTo reports whether the record's onboarding belongs to the wallet: the
// wallet verified the VIN. Until a vehicle is minted for the VIN, only that wallet
// may move its onboarding forward; once one is, the vehicle's owner may.
func IsBoundTo(record *dbmodels.Vin, wallet common.Address) bool {
	return record.OwnerAddress.Valid && common.HexToAddress(record.OwnerAddress.String) == wallet
}

// checkJobOwner cancels a job whose record's onboarding is bound to a wallet other
// than the one that queued the job: another wallet took the onboarding over after
// the job was queued. A record with a minted vehicle is the vehicle owner's, which
// the chain checks with the owner's signature, so it's left to the job.
func checkJobOwner(record *dbmodels.Vin, owner common.Address) error {
	if record.VehicleTokenID.Valid || !record.OwnerAddress.Valid || IsBoundTo(record, owner) {
		return nil
	}
	return river.JobCancel(fmt.Errorf("the onboarding of VIN %s belongs to wallet %s, not %s", record.Vin, record.OwnerAddress.String, owner.Hex()))
}

// JobLister is the part of the River client that looks up a VIN's jobs.
type JobLister interface {
	JobList(ctx context.Context, params *river.JobListParams) (*river.JobListResult, error)
}

// liveJobStates are the states of a job that is queued or working.
var liveJobStates = []rivertype.JobState{
	rivertype.JobStateAvailable,
	rivertype.JobStatePending,
	rivertype.JobStateRetryable,
	rivertype.JobStateRunning,
	rivertype.JobStateScheduled,
}

// HasLiveJob reports whether a verify or mint job for the VIN is queued or working.
func HasLiveJob(ctx context.Context, jobs JobLister, vin string) (bool, error) {
	return hasLiveJob(ctx, jobs, vin, VerifyArgs{}.Kind(), OnboardingArgs{}.Kind())
}

// HasLiveDisconnectJob reports whether a disconnect job for the VIN is queued or
// working.
func HasLiveDisconnectJob(ctx context.Context, jobs JobLister, vin string) (bool, error) {
	return hasLiveJob(ctx, jobs, vin, DisconnectArgs{}.Kind())
}

func hasLiveJob(ctx context.Context, jobs JobLister, vin string, kinds ...string) (bool, error) {
	list, err := jobs.JobList(ctx, river.NewJobListParams().
		Kinds(kinds...).
		States(liveJobStates...).
		Where("args->>'vin' = @vin", river.NamedArgs{"vin": vin}).
		First(1))
	if err != nil {
		return false, fmt.Errorf("failed to list jobs for VIN %s: %w", vin, err)
	}
	return len(list.Jobs) > 0, nil
}
