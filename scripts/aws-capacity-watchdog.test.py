# /// script
# requires-python = ">=3.13"
# dependencies = ["boto3==1.44.23", "pyyaml==6.0.4"]
# ///
"""Exercise the exact CloudFormation handler with the EC2 SDK paginator offline."""

import datetime as dt
import os
import unittest
from pathlib import Path
from unittest.mock import Mock, patch

import boto3
import yaml
from botocore.exceptions import ClientError
from botocore.stub import Stubber

TEMPLATE = Path(__file__).resolve().parents[1] / "deploy/aws/capacity-watchdog.yaml"
RESOURCES = yaml.load(TEMPLATE.read_text(), Loader=yaml.BaseLoader)["Resources"]
SCAN = RESOURCES["Scan"]["Properties"]
NOW = 1_800_000_000
FILTERS = [
    {"Name": "tag:crabbox", "Values": ["true"]},
    {"Name": "instance-state-name", "Values": ["running", "stopped"]},
]


def instance(expires=None, keep="false", cores=2, uptime=86400):
    tags = [{"Key": "crabbox", "Value": "true"}, {"Key": "keep", "Value": keep}]
    if expires is not None:
        tags.append({"Key": "expires_at", "Value": str(expires)})
    return {
        "State": {"Name": "running"},
        "LaunchTime": dt.datetime.fromtimestamp(NOW - uptime, dt.UTC),
        "CpuOptions": {"CoreCount": cores, "ThreadsPerCore": 2},
        "Tags": tags,
    }


class WatchdogTest(unittest.TestCase):
    def setUp(self):
        session = boto3.Session(
            aws_access_key_id="test",
            aws_secret_access_key="test",
            region_name="eu-west-1",
        )
        self.ec2 = session.client("ec2")
        self.cloudwatch = Mock()
        self.stub = Stubber(self.ec2)
        self.enterContext(self.stub)
        self.addCleanup(self.stub.assert_no_pending_responses)
        namespace = {}
        # Exercise the checked-in Lambda source directly so tests cannot drift from deployment.
        exec(SCAN["Code"]["ZipFile"], namespace)  # noqa: S102
        self.handler = namespace["handler"]

    def run_scan(self):
        clients = {"ec2": self.ec2, "cloudwatch": self.cloudwatch}
        with (
            patch.object(boto3, "client", side_effect=clients.__getitem__),
            patch.dict(os.environ, STACK="example", GRACE="900"),
            patch("time.time", return_value=NOW),
        ):
            return self.handler({}, None)

    def first_page(self):
        self.stub.add_response(
            "describe_instances",
            {
                "Reservations": [
                    {"Instances": [instance(NOW - 7200, "true", 4, 1800)]}
                ],
                "NextToken": "more",
            },
            {"Filters": FILTERS, "MaxResults": 500},
        )

    def test_complete_inventory(self):
        self.first_page()
        iso = dt.datetime.fromtimestamp(NOW - 3600, dt.UTC).isoformat()
        self.stub.add_response(
            "describe_instances",
            {
                "Reservations": [
                    {
                        "Instances": [
                            instance(iso),
                            instance(NOW - 900, "YES"),
                            instance(NOW - 899),
                        ]
                    },
                    {
                        "Instances": [
                            instance(NOW + 10),
                            instance("invalid"),
                            instance(),
                        ]
                    },
                ]
            },
            {"Filters": FILTERS, "MaxResults": 500, "NextToken": "more"},
        )
        counts = self.run_scan()
        self.assertEqual(
            counts,
            {
                "RunningVCPUs": 32,
                "StoppedEBSAttachments": 0,
                "StoppedEBSGiB": 0,
                "UnknownExpiryInstances": 2,
                "UnknownCPUInstances": 0,
                "CandidateInstances": 3,
                "CandidateVCPUs": 16,
                "KeptCandidateVCPUs": 12,
                "OldestCandidateSeconds": 3600,
                "CandidateVCPUHours": 9,
                "ScanComplete": 1,
            },
        )
        self.cloudwatch.put_metric_data.assert_called_once_with(
            Namespace="Crabbox/Capacity",
            MetricData=[
                {
                    "MetricName": name,
                    "Value": value,
                    "Dimensions": [{"Name": "Stack", "Value": "example"}],
                }
                for name, value in counts.items()
            ],
        )

    def test_incomplete_cpu_options_preserve_counts_but_suppress_capacity(self):
        missing, no_cores, no_threads, invalid = [
            instance(NOW - 3600, "true") for _ in range(4)
        ]
        del missing["CpuOptions"]
        del no_cores["CpuOptions"]["CoreCount"]
        del no_threads["CpuOptions"]["ThreadsPerCore"]
        invalid["CpuOptions"]["CoreCount"] = 0
        self.first_page()
        self.stub.add_response(
            "describe_instances",
            {"Reservations": [{"Instances": [missing, no_cores, no_threads, invalid]}]},
            {"Filters": FILTERS, "MaxResults": 500, "NextToken": "more"},
        )
        expected = {
            "UnknownCPUInstances": 4,
            "StoppedEBSAttachments": 0,
            "StoppedEBSGiB": 0,
            "UnknownExpiryInstances": 0,
            "CandidateInstances": 5,
            "OldestCandidateSeconds": 3600,
            "ScanComplete": 1,
        }
        self.assertEqual(self.run_scan(), expected)
        sent = self.cloudwatch.put_metric_data.call_args.kwargs["MetricData"]
        self.assertEqual({item["MetricName"]: item["Value"] for item in sent}, expected)

    def test_missing_launch_time_suppresses_only_age_based_gauges(self):
        missing = instance(NOW - 3600)
        del missing["LaunchTime"]
        self.stub.add_response(
            "describe_instances",
            {"Reservations": [{"Instances": [missing, instance(NOW - 7200)]}]},
            {"Filters": FILTERS, "MaxResults": 500},
        )
        counts = self.run_scan()
        self.assertEqual(counts["CandidateInstances"], 2)
        self.assertEqual(counts["CandidateVCPUs"], 8)
        self.assertEqual(counts["ScanComplete"], 1)
        self.assertNotIn("OldestCandidateSeconds", counts)
        self.assertNotIn("CandidateVCPUHours", counts)

    def test_stopped_storage_is_separate_from_running_capacity(self):
        stopped = instance(NOW - 7200, "true")
        stopped["State"]["Name"] = "stopped"
        del stopped["CpuOptions"]
        stopped["BlockDeviceMappings"] = [
            {"Ebs": {"Status": status, "VolumeId": volume_id}}
            for status, volume_id in (
                ("attached", "vol-first"),
                ("attached", "vol-second"),
                ("attached", "vol-first"),
                ("detached", "vol-unattached"),
            )
        ]
        stopped["BlockDeviceMappings"].append({"DeviceName": "/dev/example"})
        diskless = {"State": {"Name": "stopped"}}
        running = instance(NOW - 900)
        running["BlockDeviceMappings"] = [{"Ebs": {"Status": "attached"}}]
        self.stub.add_response(
            "describe_instances",
            {"Reservations": [{"Instances": [running]}], "NextToken": "more"},
            {"Filters": FILTERS, "MaxResults": 500},
        )
        self.stub.add_response(
            "describe_instances",
            {"Reservations": [{"Instances": [stopped, diskless]}]},
            {"Filters": FILTERS, "MaxResults": 500, "NextToken": "more"},
        )
        volume_params = {
            "Filters": [{"Name": "volume-id", "Values": ["vol-first", "vol-second"]}],
            "MaxResults": 100,
        }
        self.stub.add_response(
            "describe_volumes",
            {"Volumes": [{"VolumeId": "vol-second", "Size": 80}], "NextToken": "more"},
            volume_params,
        )
        self.stub.add_response(
            "describe_volumes",
            {"Volumes": [{"VolumeId": "vol-first", "Size": 400}]},
            {**volume_params, "NextToken": "more"},
        )
        counts = self.run_scan()
        self.assertEqual(counts["StoppedEBSAttachments"], 3)
        self.assertEqual(counts["StoppedEBSGiB"], 480)
        instance_metrics, storage_metrics = [
            {metric["MetricName"]: metric["Value"] for metric in call.kwargs["MetricData"]}
            for call in self.cloudwatch.put_metric_data.call_args_list
        ]
        self.assertEqual(instance_metrics["ScanComplete"], 1)
        self.assertNotIn("StoppedEBSGiB", instance_metrics)
        self.assertEqual(storage_metrics, {"StoppedEBSGiB": 480})
        self.assertEqual(counts["RunningVCPUs"], 4)
        self.assertEqual(counts["CandidateInstances"], 1)
        self.assertEqual(counts["KeptCandidateVCPUs"], 0)
        self.assertEqual(counts["UnknownExpiryInstances"], 0)
        self.assertEqual(counts["OldestCandidateSeconds"], 900)

    def test_incomplete_volume_inventory_preserves_instance_metrics(self):
        for failure in ("absent", "missing-page", "missing-size", "read-denied", "missing-id"):
            with self.subTest(failure=failure):
                self.cloudwatch.reset_mock()
                ebs = {"Status": "attached"}
                if failure != "missing-id":
                    ebs["VolumeId"] = "vol-expected"
                stopped = {
                    "State": {"Name": "stopped"},
                    "BlockDeviceMappings": [{"Ebs": ebs}],
                }
                self.stub.add_response(
                    "describe_instances",
                    {"Reservations": [{"Instances": [stopped, instance(NOW - 3600)]}]},
                    {"Filters": FILTERS, "MaxResults": 500},
                )
                params = {
                    "Filters": [{"Name": "volume-id", "Values": ["vol-expected"]}],
                    "MaxResults": 100,
                }
                if failure == "read-denied":
                    self.stub.add_client_error(
                        "describe_volumes", "UnauthorizedOperation", expected_params=params
                    )
                elif failure != "missing-id":
                    volumes = [] if failure == "absent" else [{"VolumeId": "vol-expected"}]
                    page = {} if failure == "missing-page" else {"Volumes": volumes}
                    self.stub.add_response("describe_volumes", page, params)
                counts = self.run_scan()
                self.assertNotIn("StoppedEBSGiB", counts)
                self.assertEqual(counts["StoppedEBSAttachments"], 1)
                self.assertEqual(counts["CandidateInstances"], 1)
                self.assertEqual(counts["ScanComplete"], 1)
                self.cloudwatch.put_metric_data.assert_called_once()

    def test_empty_region_resets_counts(self):
        self.stub.add_response(
            "describe_instances",
            {"Reservations": []},
            {"Filters": FILTERS, "MaxResults": 500},
        )
        counts = self.run_scan()
        self.assertEqual(counts.pop("ScanComplete"), 1)
        self.assertEqual(set(counts.values()), {0})

    def test_failed_second_page_emits_no_partial_metrics_or_heartbeat(self):
        self.first_page()
        self.stub.add_client_error(
            "describe_instances",
            "UnauthorizedOperation",
            expected_params={
                "Filters": FILTERS,
                "MaxResults": 500,
                "NextToken": "more",
            },
        )
        with self.assertRaises(ClientError):
            self.run_scan()
        self.cloudwatch.put_metric_data.assert_not_called()

    def test_oldest_candidate_alarm_is_independent_of_candidate_count(self):
        alarm = RESOURCES["OldestCandidateAlarm"]
        self.assertEqual(alarm["Type"], "AWS::CloudWatch::Alarm")
        props = alarm["Properties"]
        self.assertEqual(props["Namespace"], "Crabbox/Capacity")
        self.assertEqual(
            props["Dimensions"], [{"Name": "Stack", "Value": "AWS::StackName"}]
        )
        self.assertEqual(props["MetricName"], "OldestCandidateSeconds")
        self.assertEqual(props["ComparisonOperator"], "GreaterThanOrEqualToThreshold")
        self.assertEqual(props["Threshold"], "86400")
        self.assertEqual(props["Statistic"], "Maximum")
        self.assertEqual(props["Period"], "900")
        self.assertEqual(props["EvaluationPeriods"], "1")
        self.assertEqual(props["TreatMissingData"], "missing")
        self.assertNotIn("Unit", props)
        count = RESOURCES["CandidateAlarm"]["Properties"]
        self.assertEqual(count["MetricName"], "CandidateInstances")
        self.assertEqual(props["AlarmActions"], count["AlarmActions"])

        # Both scans have a candidate. A recent restart delays the age threshold.
        for uptime, age in [(86399, 86399), (90000, 86400)]:
            with self.subTest(uptime=uptime):
                candidate = instance(NOW - 86400, "true", uptime=uptime)
                self.stub.add_response(
                    "describe_instances",
                    {"Reservations": [{"Instances": [candidate]}]},
                    {"Filters": FILTERS, "MaxResults": 500},
                )
                counts = self.run_scan()
                self.assertEqual(counts["CandidateInstances"], 1)
                self.assertEqual(counts[props["MetricName"]], age)

    def test_permissions_and_missed_scans(self):
        def statements(role):
            props = RESOURCES[role]["Properties"]
            self.assertNotIn("ManagedPolicyArns", props)
            return [
                s for p in props["Policies"] for s in p["PolicyDocument"]["Statement"]
            ]

        ec2, metrics, logs = statements("ScanRole")
        self.assertEqual(ec2["Action"], ["ec2:DescribeInstances", "ec2:DescribeVolumes"])
        self.assertEqual(
            ec2["Condition"]["StringEquals"]["aws:RequestedRegion"], "AWS::Region"
        )
        self.assertEqual(metrics["Action"], "cloudwatch:PutMetricData")
        self.assertEqual(
            metrics["Condition"]["StringEquals"]["cloudwatch:namespace"],
            "Crabbox/Capacity",
        )
        self.assertEqual(logs["Action"], ["logs:CreateLogStream", "logs:PutLogEvents"])
        self.assertEqual(logs["Resource"], "ScanLogs.Arn")
        (invoke,) = statements("ScheduleRole")
        self.assertEqual(
            (invoke["Action"], invoke["Resource"]),
            ("lambda:InvokeFunction", "Scan.Arn"),
        )
        (trust,) = RESOURCES["ScheduleRole"]["Properties"]["AssumeRolePolicyDocument"][
            "Statement"
        ]
        self.assertEqual(
            trust["Condition"]["StringEquals"],
            {
                "aws:SourceAccount": "AWS::AccountId",
                "aws:SourceArn": "ScheduleGroup.Arn",
            },
        )
        self.assertEqual(
            RESOURCES["Schedule"]["Properties"]["ScheduleExpression"],
            "rate(15 minutes)",
        )
        missed = RESOURCES["MissedScanAlarm"]["Properties"]
        self.assertEqual(
            (missed["MetricName"], missed["TreatMissingData"]),
            ("ScanComplete", "breaching"),
        )


if __name__ == "__main__":
    unittest.main()
