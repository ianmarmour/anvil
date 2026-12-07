#!/usr/bin/env python3
"""Build a signed Apple Health Sync iOS Shortcut for anvil-server.

Adapted from YourOwnWeigh (MIT License, Copyright (c) 2026 Tom Anthony and contributors).
Run on macOS with the Apple Shortcuts CLI installed:
    python3 connectors/apple-health/build_shortcut.py
"""

from __future__ import annotations

import argparse
import plistlib
import subprocess
import tempfile
import uuid
from pathlib import Path

HERE = Path(__file__).resolve().parent
PLACEHOLDER = "\ufffc"


def uid() -> str:
    return str(uuid.uuid4()).upper()


def action(identifier: str, **parameters: object) -> dict:
    return {
        "WFWorkflowActionIdentifier": "is.workflow.actions." + identifier,
        "WFWorkflowActionParameters": parameters,
    }


def output(identifier: str, name: str) -> dict:
    return {"Type": "ActionOutput", "OutputUUID": identifier, "OutputName": name}


def attachment(reference: dict) -> dict:
    return {"Value": reference, "WFSerializationType": "WFTextTokenAttachment"}


def token_string(parts: list[str | dict]) -> dict:
    characters = ""
    references = {}
    for part in parts:
        if isinstance(part, str):
            characters += part
        else:
            references[f"{{{len(characters)}, 1}}"] = part
            characters += PLACEHOLDER
    return {
        "Value": {"string": characters, "attachmentsByRange": references},
        "WFSerializationType": "WFTextTokenString",
    }


def text_action(value: str | dict, name: str) -> tuple[dict, str]:
    identifier = uid()
    return (
        action(
            "gettext",
            UUID=identifier,
            CustomOutputName=name,
            WFTextActionText=value,
        ),
        identifier,
    )


def dictionary_value(key: str, source: str, source_name: str, name: str) -> tuple[dict, str]:
    identifier = uid()
    return (
        action(
            "getvalueforkey",
            UUID=identifier,
            CustomOutputName=name,
            WFDictionaryKey=key,
            WFInput=attachment(output(source, source_name)),
        ),
        identifier,
    )


def http_headers(auth: dict) -> dict:
    return {
        "Value": {
            "WFDictionaryFieldValueItems": [
                {
                    "WFItemType": 0,
                    "WFKey": token_string(["Authorization"]),
                    "WFValue": token_string(["Basic ", auth]),
                }
            ]
        },
        "WFSerializationType": "WFDictionaryFieldValue",
    }


def log_optional_metric(
    actions: list[dict],
    reading_id_uuid: str,
    date_uuid: str,
    json_key: str,
    value_name: str,
    sample_type: str,
    unit: str,
) -> None:
    """Extract a metric key from Reading and log it to Apple Health if present."""
    val_action, val_uuid = dictionary_value(json_key, reading_id_uuid, "Reading", value_name)
    actions.append(val_action)
    guard = uid()
    actions.append(
        action(
            "conditional",
            GroupingIdentifier=guard,
            WFControlFlowMode=0,
            WFCondition=100,
            WFInput={"Type": "Variable", "Variable": attachment(output(val_uuid, value_name))},
        )
    )
    actions.append(
        action(
            "health.quantity.log",
            UUID=uid(),
            WFQuantitySampleType=sample_type,
            WFQuantitySampleQuantity={
                "Value": {"Magnitude": output(val_uuid, value_name), "Unit": unit},
                "WFSerializationType": "WFQuantityFieldValue",
            },
            WFQuantitySampleDate=attachment(output(date_uuid, "Date")),
        )
    )
    actions.append(action("conditional", GroupingIdentifier=guard, WFControlFlowMode=2))


def main() -> None:
    parser = argparse.ArgumentParser(description="Build a signed Apple Health Sync iOS Shortcut for Anvil.")
    parser.add_argument("--url", default="http://YOUR-TRUENAS-IP:8080", help="Default Anvil server URL (no trailing slash)")
    parser.add_argument("--user", default="IAN", help="Default 3-letter user tag or numeric ID")
    args = parser.parse_args()

    actions: list[dict] = []
    actions.append(
        action(
            "comment",
            WFCommentActionText=(
                "Edit the three Text actions below: your Anvil server URL (including http:// or https://, "
                "no trailing slash), your Sync/Admin API password, and your 3-letter user tag (e.g. IAN) or numeric ID. "
                "Logs Weight, Body Fat %, Lean Body Mass, BMI, and Heart Rate to Apple Health."
            ),
        )
    )

    host_action, host = text_action(args.url.rstrip("/"), "Server URL")
    password_action, password = text_action("ENTER_API_PASSWORD", "API Password")
    user_action, user = text_action(args.user, "User ID or Short Name")
    actions.extend([host_action, password_action, user_action])

    creds_action, creds = text_action(
        token_string(["reader:", output(password, "API Password")]),
        "Basic Credentials",
    )
    actions.append(creds_action)
    encoded = uid()
    actions.append(
        action(
            "base64encode",
            UUID=encoded,
            CustomOutputName="Encoded Credentials",
            WFEncodeMode="Encode",
            WFBase64LineBreakMode="None",
            WFInput=attachment(output(creds, "Basic Credentials")),
        )
    )
    auth = output(encoded, "Encoded Credentials")

    repeat_group = uid()
    actions.append(
        action(
            "repeat.count",
            GroupingIdentifier=repeat_group,
            WFControlFlowMode=0,
            WFRepeatCount=100,
        )
    )

    endpoint = token_string(
        [
            output(host, "Server URL"),
            "/api/users/",
            output(user, "User ID or Short Name"),
            "/health-sync/next?since=2026-01-01",
        ]
    )
    next_request = uid()
    actions.append(
        action(
            "downloadurl",
            UUID=next_request,
            CustomOutputName="Next Reading Response",
            WFURL=endpoint,
            WFHTTPMethod="GET",
            WFHTTPHeaders=http_headers(auth),
        )
    )

    response_text = uid()
    actions.append(
        action(
            "detect.text",
            UUID=response_text,
            CustomOutputName="Response Text",
            WFInput=attachment(output(next_request, "Next Reading Response")),
        )
    )
    response_group = uid()
    actions.append(
        action(
            "conditional",
            GroupingIdentifier=response_group,
            WFControlFlowMode=0,
            WFCondition=99,
            WFConditionalActionString='"reading":',
            WFInput={
                "Type": "Variable",
                "Variable": attachment(output(response_text, "Response Text")),
            },
        )
    )
    response_dict = uid()
    actions.append(
        action(
            "detect.dictionary",
            UUID=response_dict,
            CustomOutputName="JSON Response",
            WFInput=attachment(output(response_text, "Response Text")),
        )
    )
    actions.append(action("conditional", GroupingIdentifier=response_group, WFControlFlowMode=1))
    actions.append(
        action(
            "alert",
            WFAlertActionTitle=token_string(["Anvil Sync Failed"]),
            WFAlertActionMessage=token_string(
                [
                    "The server did not return a valid reading response. Check your Server URL, "
                    "API password, and 3-letter user tag."
                ]
            ),
            WFAlertActionCancelButtonShown=False,
        )
    )
    actions.append(action("exit"))
    actions.append(action("conditional", GroupingIdentifier=response_group, WFControlFlowMode=2))

    reading_action, reading = dictionary_value("reading", response_dict, "JSON Response", "Reading")
    actions.append(reading_action)

    cond_group = uid()
    actions.append(
        action(
            "conditional",
            GroupingIdentifier=cond_group,
            WFControlFlowMode=0,
            WFCondition=100,
            WFInput={"Type": "Variable", "Variable": attachment(output(reading, "Reading"))},
        )
    )
    weight_action, weight = dictionary_value("weight_kg", reading, "Reading", "Weight kg")
    date_action, date_text = dictionary_value("date", reading, "Reading", "Reading Date")
    id_action, reading_id = dictionary_value("id", reading, "Reading", "Reading ID")
    actions.extend([weight_action, date_action, id_action])

    wp_group = uid()
    actions.append(
        action(
            "conditional",
            GroupingIdentifier=wp_group,
            WFControlFlowMode=0,
            WFCondition=100,
            WFInput={"Type": "Variable", "Variable": attachment(output(weight, "Weight kg"))},
        )
    )

    date_val = uid()
    actions.append(
        action(
            "date",
            UUID=date_val,
            WFDateActionMode="Specified Date",
            WFDateActionDate=token_string([output(date_text, "Reading Date")]),
        )
    )
    actions.append(
        action(
            "health.quantity.log",
            UUID=uid(),
            WFQuantitySampleType="Weight",
            WFQuantitySampleQuantity={
                "Value": {"Magnitude": output(weight, "Weight kg"), "Unit": "kg"},
                "WFSerializationType": "WFQuantityFieldValue",
            },
            WFQuantitySampleDate=attachment(output(date_val, "Date")),
        )
    )
    log_optional_metric(actions, reading, date_val, "body_fat_pct", "Body Fat %", "Body Fat Percentage", "%")
    log_optional_metric(actions, reading, date_val, "lean_body_mass_kg", "Lean Body Mass kg", "Lean Body Mass", "kg")
    log_optional_metric(actions, reading, date_val, "bmi", "BMI", "Body Mass Index", "count")
    log_optional_metric(actions, reading, date_val, "heart_rate_bpm", "Heart Rate bpm", "Heart Rate", "count/min")

    ack_url = token_string(
        [
            output(host, "Server URL"),
            "/api/users/",
            output(user, "User ID or Short Name"),
            "/health-sync/ack?reading_id=",
            output(reading_id, "Reading ID"),
        ]
    )
    actions.append(
        action(
            "downloadurl",
            UUID=uid(),
            WFURL=ack_url,
            WFHTTPMethod="POST",
            WFHTTPHeaders=http_headers(auth),
        )
    )
    actions.append(action("conditional", GroupingIdentifier=wp_group, WFControlFlowMode=1))
    actions.append(action("exit"))
    actions.append(action("conditional", GroupingIdentifier=wp_group, WFControlFlowMode=2))
    actions.append(action("conditional", GroupingIdentifier=cond_group, WFControlFlowMode=1))
    actions.append(action("exit"))
    actions.append(action("conditional", GroupingIdentifier=cond_group, WFControlFlowMode=2))
    actions.append(
        action("repeat.count", GroupingIdentifier=repeat_group, WFControlFlowMode=2, UUID=uid())
    )

    workflow = {
        "WFWorkflowName": "Anvil Health Sync",
        "WFWorkflowActions": actions,
        "WFWorkflowClientVersion": "2700.0.4",
        "WFWorkflowMinimumClientVersion": 900,
        "WFWorkflowMinimumClientVersionString": "900",
        "WFWorkflowIcon": {"WFWorkflowIconGlyphNumber": 59834, "WFWorkflowIconStartColor": 431817727},
        "WFWorkflowInputContentItemClasses": [],
        "WFWorkflowOutputContentItemClasses": [],
        "WFWorkflowTypes": [],
        "WFWorkflowHasOutputFallback": False,
    }

    unsigned = HERE / "Anvil Health Sync.unsigned.plist"
    signed = HERE / "Anvil Health Sync.shortcut"
    unsigned.write_bytes(plistlib.dumps(workflow, fmt=plistlib.FMT_XML, sort_keys=False))
    with tempfile.TemporaryDirectory(prefix="anvil-shortcut-") as tmp:
        unsigned_bin = Path(tmp) / "unsigned.shortcut"
        unsigned_bin.write_bytes(plistlib.dumps(workflow, fmt=plistlib.FMT_BINARY, sort_keys=False))
        subprocess.run(
            ["shortcuts", "sign", "--mode", "anyone", "--input", str(unsigned_bin), "--output", str(signed)],
            check=True,
        )
    print(f"Built {signed}")


if __name__ == "__main__":
    main()
