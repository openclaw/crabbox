import type { AWSTransientAMIRegistration } from "./aws";

export const awsTransientAMIPrefix = "aws-transient-ami:";
export const awsTransientAMISettleMs = 15 * 60 * 1000;
export const awsTransientAMIRetryMs = 5 * 60 * 1000;

export interface AWSTransientAMIRecord extends AWSTransientAMIRegistration {
  accountID: string;
  region: string;
  leaseID: string;
  leaseCreatedAt: string;
  dispatchStartedAt: string;
  coordinatorGeneration: string;
  retryAt: number;
  imageID?: string;
  firstAbsentAt?: number;
}

export function awsTransientAMISnapshotPrefix(
  accountID: string,
  region: string,
  snapshotID: string,
): string {
  return awsTransientAMIPrefix + `${accountID}:${region}:${snapshotID}:`;
}

export function awsTransientAMIKey(
  record: Pick<AWSTransientAMIRecord, "accountID" | "region" | "snapshotID" | "nonce">,
): string {
  return (
    awsTransientAMISnapshotPrefix(record.accountID, record.region, record.snapshotID) + record.nonce
  );
}
