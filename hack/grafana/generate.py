#!/usr/bin/env python3
"""Writes the Grafana dashboards in config/monitoring/dashboards.

Run it through `make grafana-dashboards` after changing a panel here, and
commit the JSON: the chart copies it (make helm-chart), and
TestMonitoringAssets checks every forge_operator_ and anvil_ series the
dashboards and alerts use is one the code exports.

The forge dashboard selects on the forge label, which the ServiceMonitors the
operator makes add to everything scraped for a Forge; the operator's own
series name the Forge in name instead.
"""

import json
import os

OUT = os.path.join(os.path.dirname(__file__), "..", "..", "config", "monitoring", "dashboards")

DATASOURCE = {"type": "prometheus", "uid": "${datasource}"}


class Layout:
    """Places panels left to right on Grafana's 24-column grid."""

    def __init__(self):
        self.panels = []
        self.x = 0
        self.y = 0
        self.row_height = 0
        self.next_id = 1

    def row(self, title):
        self.newline()
        self.panels.append({
            "id": self.take_id(), "type": "row", "title": title, "collapsed": False,
            "gridPos": {"h": 1, "w": 24, "x": 0, "y": self.y}, "panels": [],
        })
        self.y += 1

    def newline(self):
        if self.x:
            self.y += self.row_height
        self.x = 0
        self.row_height = 0

    def take_id(self):
        i = self.next_id
        self.next_id += 1
        return i

    def add(self, panel, w, h):
        if self.x + w > 24:
            self.newline()
        panel["id"] = self.take_id()
        panel["gridPos"] = {"h": h, "w": w, "x": self.x, "y": self.y}
        panel["datasource"] = DATASOURCE
        self.panels.append(panel)
        self.x += w
        self.row_height = max(self.row_height, h)


def target(expr, legend="", instant=False, fmt=None):
    t = {"datasource": DATASOURCE, "expr": expr, "legendFormat": legend or "__auto", "refId": "A"}
    if instant:
        t["instant"] = True
        t["range"] = False
    if fmt:
        t["format"] = fmt
    return t


def refs(targets):
    for i, t in enumerate(targets):
        t["refId"] = chr(ord("A") + i)
    return targets


def stat(title, targets, unit="none", description="", thresholds=None, mappings=None, text_mode="auto",
         color_mode="value", decimals=None):
    defaults = {
        "unit": unit,
        "color": {"mode": "thresholds"},
        "thresholds": {"mode": "absolute", "steps": thresholds or [{"color": "green", "value": None}]},
        "mappings": mappings or [],
    }
    if decimals is not None:
        defaults["decimals"] = decimals
    return {
        "type": "stat", "title": title, "description": description,
        "targets": refs(targets),
        "fieldConfig": {"defaults": defaults, "overrides": []},
        "options": {
            "reduceOptions": {"calcs": ["lastNotNull"], "fields": "", "values": False},
            "colorMode": color_mode, "graphMode": "none", "textMode": text_mode,
            "justifyMode": "auto", "orientation": "auto",
        },
    }


def timeseries(title, targets, unit="none", description="", stack=False, min_zero=True, bars=False):
    custom = {
        "drawStyle": "bars" if bars else "line", "lineWidth": 1, "fillOpacity": 80 if bars else 10,
        "showPoints": "never", "spanNulls": False,
        "stacking": {"mode": "normal" if stack else "none", "group": "A"},
    }
    defaults = {"unit": unit, "custom": custom, "color": {"mode": "palette-classic"}}
    if min_zero:
        defaults["min"] = 0
    return {
        "type": "timeseries", "title": title, "description": description,
        "targets": refs(targets),
        "fieldConfig": {"defaults": defaults, "overrides": []},
        "options": {
            "legend": {"displayMode": "list", "placement": "bottom", "showLegend": True},
            "tooltip": {"mode": "multi", "sort": "desc"},
        },
    }


def table(title, targets, description="", columns=None, unit_overrides=None):
    """An instant table. columns maps a label (or Value) to its header, in order."""
    transformations = [{"id": "merge", "options": {}}] if len(targets) > 1 else []
    if columns:
        exclude = {"Time": True, "__name__": True, "job": True, "instance": True, "endpoint": True,
                   "service": True, "pod": True, "container": True, "prometheus": True}
        transformations.append({"id": "organize", "options": {
            "excludeByName": {k: v for k, v in exclude.items() if k not in columns},
            "indexByName": {k: i for i, k in enumerate(columns)},
            "renameByName": columns,
        }})
    overrides = []
    for field, cfg in (unit_overrides or {}).items():
        overrides.append({"matcher": {"id": "byName", "options": field},
                          "properties": [{"id": k, "value": v} for k, v in cfg.items()]})
    return {
        "type": "table", "title": title, "description": description,
        "targets": refs(targets), "transformations": transformations,
        "fieldConfig": {"defaults": {"custom": {"align": "auto"}}, "overrides": overrides},
        "options": {"showHeader": True, "cellHeight": "sm", "footer": {"show": False}},
    }


def bargauge(title, targets, unit="none", description=""):
    return {
        "type": "bargauge", "title": title, "description": description,
        "targets": refs(targets),
        "fieldConfig": {"defaults": {"unit": unit, "min": 0, "color": {"mode": "continuous-BlYlRd"}}, "overrides": []},
        "options": {
            "displayMode": "gradient", "orientation": "horizontal", "showUnfilled": True,
            "reduceOptions": {"calcs": ["lastNotNull"], "fields": "", "values": False},
        },
    }


def variable_datasource():
    return {"name": "datasource", "label": "Data source", "type": "datasource", "query": "prometheus",
            "current": {}, "hide": 0, "refresh": 1, "regex": "", "options": []}


def variable_query(name, label, query, multi=False, include_all=False):
    v = {
        "name": name, "label": label, "type": "query", "datasource": DATASOURCE,
        "query": {"query": query, "refId": name}, "definition": query,
        "refresh": 2, "sort": 1, "hide": 0, "multi": multi, "includeAll": include_all,
        "current": {}, "options": [], "regex": "",
    }
    if include_all:
        v["allValue"] = ".*"
    return v


def dashboard(uid, title, description, tags, panels, variables, refresh="1m"):
    return {
        "uid": uid, "title": title, "description": description, "tags": tags,
        "editable": True, "graphTooltip": 1, "schemaVersion": 39, "version": 1,
        "time": {"from": "now-24h", "to": "now"}, "refresh": refresh, "timezone": "",
        "annotations": {"list": []}, "links": [],
        "templating": {"list": variables},
        "panels": panels,
    }


UP_MAPPINGS = [{"type": "value", "options": {
    "0": {"text": "Down", "color": "red", "index": 0},
    "1": {"text": "Up", "color": "green", "index": 1},
}}]
READY_MAPPINGS = [{"type": "value", "options": {
    "0": {"text": "Not ready", "color": "red", "index": 0},
    "1": {"text": "Ready", "color": "green", "index": 1},
}}]
RED_BELOW_1 = [{"color": "red", "value": None}, {"color": "green", "value": 1}]


def forge_dashboard():
    sel = 'namespace="$namespace", forge="$forge"'
    gitea = sel + ', endpoint="metrics"'
    anvil = sel + ', endpoint="anvil-metrics"'
    op = 'namespace="$namespace", name="$forge"'
    l = Layout()

    l.row("Overview")
    l.add(stat("Forge", [target(f"max(up{{{gitea}}})", instant=True)], mappings=UP_MAPPINGS,
               thresholds=RED_BELOW_1, color_mode="background",
               description="Whether Prometheus scrapes the forge's /metrics."), 3, 4)
    l.add(stat("Ready", [target(f'max(forge_operator_resource_ready{{kind="Forge", {op}}})', instant=True)],
               mappings=READY_MAPPINGS, thresholds=RED_BELOW_1, color_mode="background",
               description="The Forge's Ready condition, as the operator reports it."), 3, 4)
    l.add(stat("Anvil", [target(f"max(up{{{anvil}}})", instant=True)], mappings=UP_MAPPINGS,
               thresholds=RED_BELOW_1, color_mode="background",
               description="Whether Prometheus scrapes the anvil sidecar."), 3, 4)
    l.add(stat("Version", [target(f"max by (version) (gitea_build_info{{{gitea}}})", "{{version}}", instant=True)],
               text_mode="name", color_mode="none"), 3, 4)
    l.add(stat("Uptime", [target(f"time() - max(process_start_time_seconds{{{gitea}}})", instant=True)],
               unit="s", decimals=0), 3, 4)
    l.add(stat("Users", [target(f"max(gitea_users{{{gitea}}})", instant=True)]), 3, 4)
    l.add(stat("Repositories", [target(f"max(gitea_repositories{{{gitea}}})", instant=True)]), 3, 4)
    l.add(stat("Organizations", [target(f"max(gitea_organizations{{{gitea}}})", instant=True)]), 3, 4)

    l.row("Content")
    l.add(timeseries("Users, repositories and organizations", [
        target(f"max(gitea_users{{{gitea}}})", "users"),
        target(f"max(gitea_repositories{{{gitea}}})", "repositories"),
        target(f"max(gitea_organizations{{{gitea}}})", "organizations"),
        target(f"max(gitea_teams{{{gitea}}})", "teams"),
        target(f"max(gitea_mirrors{{{gitea}}})", "mirrors"),
    ]), 12, 8)
    l.add(timeseries("Issues and pull requests", [
        target(f"max(gitea_issues_open{{{gitea}}})", "open"),
        target(f"max(gitea_issues_closed{{{gitea}}})", "closed"),
    ], description="Gitea and Forgejo count pull requests as issues.", stack=True), 12, 8)
    l.add(timeseries("Activity per hour", [
        target(f"max(delta(gitea_comments{{{gitea}}}[1h]))", "comments"),
        target(f"max(delta(gitea_issues{{{gitea}}}[1h]))", "issues and pull requests"),
        target(f"max(delta(gitea_releases{{{gitea}}}[1h]))", "releases"),
        target(f"max(delta(gitea_repositories{{{gitea}}}[1h]))", "repositories"),
        target(f"max(delta(gitea_users{{{gitea}}}[1h]))", "users"),
    ], description="Change over the past hour in what the forge counts; negative when things are deleted.",
        min_zero=False), 12, 8)
    l.add(bargauge("Open issues by repository (top 10)", [
        target(f"topk(10, max by (repository) (gitea_issues_by_repository{{{gitea}}}))", "{{repository}}", instant=True),
    ]), 12, 8)
    l.add(timeseries("Webhooks", [
        target(f"max(gitea_webhooks{{{gitea}}})", "webhooks"),
        target(f"max(gitea_hooktasks{{{gitea}}})", "deliveries kept"),
    ], description="Webhooks, and the deliveries the forge keeps in its history."), 12, 8)
    l.add(timeseries("Keys, sources and applications", [
        target(f"max(gitea_publickeys{{{gitea}}})", "SSH keys"),
        target(f"max(gitea_loginsources{{{gitea}}})", "login sources"),
        target(f"max(gitea_oauths{{{gitea}}})", "OAuth2 applications"),
        target(f"max(gitea_attachments{{{gitea}}})", "attachments"),
    ]), 12, 8)

    l.row("Runtime")
    l.add(timeseries("CPU", [
        target(f"rate(process_cpu_seconds_total{{{gitea}}}[$__rate_interval])", "forge"),
        target(f"rate(process_cpu_seconds_total{{{anvil}}}[$__rate_interval])", "anvil"),
    ], unit="short", description="CPU cores used."), 8, 8)
    l.add(timeseries("Memory", [
        target(f"process_resident_memory_bytes{{{gitea}}}", "forge resident"),
        target(f"go_memstats_heap_inuse_bytes{{{gitea}}}", "forge heap"),
        target(f"process_resident_memory_bytes{{{anvil}}}", "anvil resident"),
    ], unit="bytes"), 8, 8)
    l.add(timeseries("Goroutines and open files", [
        target(f"go_goroutines{{{gitea}}}", "forge goroutines"),
        target(f"process_open_fds{{{gitea}}}", "forge open files"),
        target(f"go_goroutines{{{anvil}}}", "anvil goroutines"),
    ]), 8, 8)
    l.add(timeseries("Container restarts", [
        target('max by (container) (increase(kube_pod_container_status_restarts_total'
               '{namespace="$namespace", pod=~"$forge-[0-9]+"}[1h]))', "{{container}}"),
    ], description="Restarts per hour of the forge pod's containers, from kube-state-metrics. Anvil also "
                   "restarts the pod to load changed login sources: see Anvil below.", bars=True), 12, 7)
    l.add(timeseries("Pod restarts by anvil", [
        target(f'sum by (result) (increase(anvil_forge_restarts_total{{{anvil}}}[1h]))', "{{result}}"),
    ], description="Restarts anvil made to load changed login sources, per hour. They count from when the "
                   "pod started, so one is often seen only as the new pod's process start.", bars=True), 12, 7)

    l.row("Backups")
    l.add(stat("Last backup", [target(
        f"time() - (max(forge_operator_backup_last_success_timestamp_seconds{{{op}}}) > 0)", instant=True)],
        unit="s", decimals=0, description="Time since the latest backup completed. Empty while none has.",
        thresholds=[{"color": "green", "value": None}, {"color": "orange", "value": 90000},
                    {"color": "red", "value": 172800}]), 4, 6)
    l.add(stat("Backups by phase", [target(
        f"max by (phase) (forge_operator_backups{{{op}}})", "{{phase}}", instant=True)],
        text_mode="value_and_name"), 8, 6)
    l.add(stat("Latest size", [target(f"max(anvil_backup_size_bytes{{{anvil}}})", instant=True)],
               unit="bytes", description="Size of the latest backup this anvil wrote since it started."), 4, 6)
    l.add(timeseries("Backups written", [
        target(f"sum by (result) (increase(anvil_backups_total{{{anvil}}}[1h]))", "{{result}}"),
    ], bars=True, description="Backups anvil finished per hour, by result."), 8, 6)
    l.add(timeseries("Backup duration", [
        target(f"histogram_quantile(0.5, sum by (le) (rate(anvil_backup_duration_seconds_bucket{{{anvil}}}[6h])))",
               "median"),
        target(f"histogram_quantile(0.95, sum by (le) (rate(anvil_backup_duration_seconds_bucket{{{anvil}}}[6h])))",
               "95th percentile"),
    ], unit="s", description="How long completed backups took, over the past six hours."), 12, 7)
    l.add(timeseries("Time since the last backup", [
        target(f"time() - (max(forge_operator_backup_last_success_timestamp_seconds{{{op}}}) > 0)", "completed"),
        target(f"time() - max(forge_operator_backup_last_schedule_timestamp_seconds{{{op}}})", "scheduled"),
    ], unit="s"), 12, 7)

    l.row("Anvil")
    l.add(timeseries("Login source and backup reconciles", [
        target(f"sum by (controller, result) (rate(controller_runtime_reconcile_total{{{anvil}}}[$__rate_interval]))",
               "{{controller}} {{result}}"),
    ], unit="ops", description="Reconciles of Auths (login sources) and Backups by anvil.", stack=True), 8, 8)
    l.add(timeseries("Reconcile errors", [
        target(f"sum by (controller) (rate(controller_runtime_reconcile_errors_total{{{anvil}}}[$__rate_interval]))",
               "{{controller}}"),
    ], unit="ops"), 8, 8)
    l.add(timeseries("Admin account checks", [
        target(f"sum by (result) (increase(anvil_admin_syncs_total{{{anvil}}}[1h]))", "{{result}}"),
    ], description="anvil checks the admin account against its Secret every few seconds. reset means it "
                   "changed the account back; failed means it couldn't check.", bars=True), 8, 8)

    l.row("Database")
    db = sel + ', job=~".*-db-metrics"'
    l.add(stat("Database", [target(f"max(pg_up{{{db}}} or cnpg_collector_up{{{db}}})", instant=True)],
               mappings=UP_MAPPINGS, thresholds=RED_BELOW_1, color_mode="background",
               description="Whether the exporter reaches Postgres: the postgres-exporter sidecar with zalando, "
                           "CloudNativePG's own with cnpg."), 4, 7)
    l.add(timeseries("Connections", [
        target(f"sum by (pod) (pg_stat_activity_count{{{db}}})", "{{pod}}"),
        target(f"sum by (pod) (cnpg_backends_total{{{db}}})", "{{pod}}"),
    ]), 10, 7)
    l.add(timeseries("Database size", [
        target(f'max by (datname) (pg_database_size_bytes{{{db}, datname!~"template.*|postgres"}})', "{{datname}}"),
        target(f'max by (datname) (cnpg_pg_database_size_bytes{{{db}, datname!~"template.*|postgres"}})', "{{datname}}"),
    ], unit="bytes"), 10, 7)
    l.add(timeseries("Transactions", [
        target(f'sum(rate(pg_stat_database_xact_commit{{{db}}}[$__rate_interval]))'
               f' or sum(rate(cnpg_pg_stat_database_xact_commit{{{db}}}[$__rate_interval]))', "commits"),
        target(f'sum(rate(pg_stat_database_xact_rollback{{{db}}}[$__rate_interval]))'
               f' or sum(rate(cnpg_pg_stat_database_xact_rollback{{{db}}}[$__rate_interval]))', "rollbacks"),
    ], unit="ops"), 12, 7)
    l.add(timeseries("Deadlocks and conflicts", [
        target(f'sum(increase(pg_stat_database_deadlocks{{{db}}}[1h]))'
               f' or sum(increase(cnpg_pg_stat_database_deadlocks{{{db}}}[1h]))', "deadlocks"),
        target(f'sum(increase(pg_stat_database_conflicts{{{db}}}[1h]))'
               f' or sum(increase(cnpg_pg_stat_database_conflicts{{{db}}}[1h]))', "conflicts"),
    ], description="Per hour."), 12, 7)

    l.row("Cache (Valkey)")
    vk = 'namespace="$namespace", pod=~"$forge-valkey-.*"'
    l.add(stat("Valkey", [target(f"min(redis_up{{{vk}}})", instant=True)], mappings=UP_MAPPINGS,
               thresholds=RED_BELOW_1, color_mode="background",
               description="With spec.valkey: whether every Valkey node is up. Empty without it."), 4, 7)
    l.add(timeseries("Memory", [target(f"redis_memory_used_bytes{{{vk}}}", "{{pod}}")], unit="bytes"), 10, 7)
    l.add(timeseries("Commands", [
        target(f"sum by (pod) (rate(redis_commands_processed_total{{{vk}}}[$__rate_interval]))", "{{pod}}"),
    ], unit="ops"), 10, 7)

    variables = [
        variable_datasource(),
        variable_query("namespace", "Namespace", 'label_values(gitea_build_info{forge!=""}, namespace)'),
        variable_query("forge", "Forge", 'label_values(gitea_build_info{namespace="$namespace", forge!=""}, forge)'),
    ]
    return dashboard("forge-operator-forge", "Forge", "A Gitea or Forgejo the forge-operator runs: its content, "
                     "runtime, backups, anvil sidecar, database and cache.", ["forge-operator", "gitea", "forgejo"],
                     l.panels, variables)


def operator_dashboard():
    # The operator's series carry no forge label; anvil's, scraped with the
    # forge's ServiceMonitor, do.
    op = 'job=~"$job", forge=""'
    ns = 'namespace=~"$namespace"'
    l = Layout()

    l.row("Resources")
    l.add(stat("Not ready", [target(f"sum(forge_operator_resource_ready{{{ns}}} == bool 0)", instant=True)],
               thresholds=[{"color": "green", "value": None}, {"color": "red", "value": 1}],
               color_mode="background", description="Resources whose Ready condition isn't True."), 4, 6)
    l.add(stat("Ready by kind", [target(
        f"sum by (kind) (forge_operator_resource_ready{{{ns}}})", "{{kind}}", instant=True)],
        text_mode="value_and_name", description="Ready resources of each kind."), 20, 6)
    l.add(table("Not ready", [target(f"forge_operator_resource_ready{{{ns}}} == 0", instant=True, fmt="table")],
                columns={"kind": "Kind", "namespace": "Namespace", "name": "Name"},
                description="Run kubectl describe on these for the reason."), 12, 8)
    l.add(table("Forges", [
        target(f"forge_operator_forge_info{{{ns}}}", instant=True, fmt="table"),
    ], columns={"namespace": "Namespace", "name": "Name", "flavor": "Forge", "version": "Version", "image": "Image"}),
        12, 8)

    l.row("Reconciles")
    l.add(timeseries("Reconciles", [
        target(f"sum by (controller) (rate(controller_runtime_reconcile_total{{{op}}}[$__rate_interval]))",
               "{{controller}}"),
    ], unit="ops", stack=True), 8, 8)
    l.add(timeseries("Reconcile errors", [
        target(f"sum by (controller) (rate(controller_runtime_reconcile_errors_total{{{op}}}[$__rate_interval]))",
               "{{controller}}"),
    ], unit="ops"), 8, 8)
    l.add(timeseries("Reconcile time (95th percentile)", [
        target(f"histogram_quantile(0.95, sum by (controller, le) "
               f"(rate(controller_runtime_reconcile_time_seconds_bucket{{{op}}}[$__rate_interval])))", "{{controller}}"),
    ], unit="s"), 8, 8)
    l.add(timeseries("Work queue depth", [
        target(f"sum by (name) (workqueue_depth{{{op}}})", "{{name}}"),
    ]), 8, 8)
    l.add(timeseries("Time in queue (95th percentile)", [
        target(f"histogram_quantile(0.95, sum by (name, le) "
               f"(rate(workqueue_queue_duration_seconds_bucket{{{op}}}[$__rate_interval])))", "{{name}}"),
    ], unit="s"), 8, 8)
    l.add(timeseries("Leader", [
        target(f"max by (pod) (leader_election_master_status{{{op}}})", "{{pod}}"),
    ], description="Which manager replica holds the lease.", bars=True), 8, 8)

    l.row("Object storage")
    l.add(table("Access key age", [
        target(f"time() - forge_operator_object_key_created_timestamp_seconds{{{ns}}}", instant=True, fmt="table"),
    ], columns={"namespace": "Namespace", "name": "Forge", "Value": "Age"},
        unit_overrides={"Age": {"unit": "s", "decimals": 0}},
        description="Keys rotate weekly and the replaced one is deleted a day later. Forges that use IRSA, "
                    "Pod Identity or workload identity have no key."), 12, 8)
    l.add(timeseries("Rotation failures", [
        target(f"sum by (namespace, name) (increase(forge_operator_object_key_rotation_failures_total{{{ns}}}[1h]))",
               "{{namespace}}/{{name}}"),
    ], description="Failed rotations per hour; each is retried an hour later.", bars=True), 12, 8)

    l.row("Runners")
    l.add(timeseries("Queued jobs", [
        target(f"sum by (namespace, name) (forge_operator_runner_queued_jobs{{{ns}}})", "{{namespace}}/{{name}}"),
    ], description="Actions jobs waiting for an Ephemeral Runner."), 12, 8)
    l.add(timeseries("Runner pods", [
        target(f"sum by (namespace, name, state) (forge_operator_runner_pods{{{ns}}})",
               "{{namespace}}/{{name}} {{state}}"),
    ], stack=True), 12, 8)

    l.row("Manager")
    l.add(timeseries("CPU", [
        target(f"rate(process_cpu_seconds_total{{{op}}}[$__rate_interval])", "{{pod}}"),
    ], unit="short"), 8, 7)
    l.add(timeseries("Memory", [target(f"process_resident_memory_bytes{{{op}}}", "{{pod}}")], unit="bytes"), 8, 7)
    l.add(timeseries("Kubernetes API requests", [
        target(f"sum by (code) (rate(rest_client_requests_total{{{op}}}[$__rate_interval]))", "{{code}}"),
    ], unit="reqps", stack=True), 8, 7)

    variables = [
        variable_datasource(),
        variable_query("job", "Job", 'label_values(forge_operator_resource_ready, job)', multi=True, include_all=True),
        variable_query("namespace", "Namespace", 'label_values(forge_operator_resource_ready, namespace)',
                       multi=True, include_all=True),
    ]
    return dashboard("forge-operator", "Forge operator", "The forge-operator: the state of its resources, "
                     "its reconciles, object storage keys and Ephemeral Runners.", ["forge-operator"],
                     l.panels, variables)


def main():
    os.makedirs(OUT, exist_ok=True)
    for name, board in (("forge.json", forge_dashboard()), ("forge-operator.json", operator_dashboard())):
        with open(os.path.join(OUT, name), "w") as f:
            json.dump(board, f, indent=2)
            f.write("\n")


if __name__ == "__main__":
    main()
