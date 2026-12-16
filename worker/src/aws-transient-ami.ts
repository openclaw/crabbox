import { AWSLeaseAuthorityError, EC2SpotClient, type AWSTransientAMIRegistration } from "./aws";
import { coordinatorErrorMessage } from "./coordinator-diagnostics";
import type { CoordinatorStorageView } from "./coordinator-runtime";
import type { ProviderRecoveryContext } from "./fleet";
import { coordinatorStorageEntries, storageRecordScanBatchSize } from "./storage-scan";
import type { Env } from "./types";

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

function awsTransientAMIRecords(storage: CoordinatorStorageView) {
  return coordinatorStorageEntries<AWSTransientAMIRecord>(storage, {
    prefix: awsTransientAMIPrefix,
    limit: storageRecordScanBatchSize,
    noCache: true,
  });
}

export async function visitAWSTransientAMIWakes(
  storage: CoordinatorStorageView,
  visit: (dueAt: number, key: string) => void,
): Promise<void> {
  for await (const [key, record] of awsTransientAMIRecords(storage)) {
    visit(record.retryAt, key);
  }
}

export class AWSTransientAMIMaintenance {
  constructor(
    private readonly env: Env,
    private readonly storage: CoordinatorStorageView,
    private readonly context: ProviderRecoveryContext,
  ) {}

  async run(): Promise<void> {
    const now = Date.now();
    let attempts = 0;
    for await (const [key, record] of awsTransientAMIRecords(this.storage)) {
      if (attempts >= 8) break;
      if (record.retryAt > now || awsTransientAMIKey(record) !== key) continue;
      attempts += 1;
      // Finish each recovery attempt before starting another provider mutation.
      await this.recover(key, record);
    }
  }

  private async recover(key: string, record: AWSTransientAMIRecord): Promise<void> {
    try {
      await this.reconcile(record, key);
    } catch (error) {
      console.warn("AWS transient AMI cleanup deferred:", coordinatorErrorMessage(this.env, error));
      await this.update(record, key, { ...record, retryAt: Date.now() + awsTransientAMIRetryMs });
    }
  }

  private async update(
    expected: AWSTransientAMIRecord,
    key: string,
    replacement?: AWSTransientAMIRecord,
    requireIdle = false,
  ): Promise<boolean> {
    return this.context.commitWake(replacement?.retryAt, async (transaction) => {
      const current = await transaction.get<AWSTransientAMIRecord>(key);
      if (
        !current ||
        current.nonce !== expected.nonce ||
        current.imageID !== expected.imageID ||
        current.retryAt !== expected.retryAt ||
        current.firstAbsentAt !== expected.firstAbsentAt ||
        (requireIdle && (await this.context.hasOwner(current, transaction)))
      ) {
        return false;
      }
      if (replacement) await transaction.put(key, replacement);
      else await transaction.delete(key);
      return true;
    });
  }

  private async reconcile(record: AWSTransientAMIRecord, key: string): Promise<void> {
    const retry = () =>
      this.update(record, key, {
        ...record,
        retryAt: Date.now() + awsTransientAMIRetryMs,
      });
    if (await this.context.hasOwner(record)) {
      await retry();
      return;
    }
    await new EC2SpotClient(this.env, record.region).withLeaseOperation(async (session) => {
      const identity = await session.verifiedIdentity();
      if (identity.account !== record.accountID || identity.region !== record.region) {
        throw new AWSLeaseAuthorityError("AWS transient AMI cleanup scope changed");
      }
      const image = await session.client.findTransientAMI(record, record.accountID, record.imageID);
      if (await this.context.hasOwner(record)) {
        await retry();
        return;
      }
      if (image?.deregistered) {
        await this.update(record, key, undefined, true);
        return;
      }
      if (image) {
        const observed = {
          ...record,
          imageID: image.id,
          retryAt: Date.now() + awsTransientAMIRetryMs,
        };
        delete observed.firstAbsentAt;
        // Keep the discovered identity if the process exits during deregistration.
        if (
          (await this.update(record, key, observed, true)) &&
          !(await this.context.hasOwner(observed))
        ) {
          await session.client.deregisterTransientAMI(image.id);
        }
        return;
      }
      const observedAt = Date.now();
      if (
        record.firstAbsentAt !== undefined &&
        observedAt - record.firstAbsentAt >= awsTransientAMIRetryMs
      ) {
        await this.update(record, key, undefined, true);
      } else {
        await this.update(record, key, {
          ...record,
          firstAbsentAt: record.firstAbsentAt ?? observedAt,
          retryAt: observedAt + awsTransientAMIRetryMs,
        });
      }
    });
  }
}
