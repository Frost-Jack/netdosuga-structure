"""Fast checks for boundaries of the acceptance runner's measurement code."""

import json
from pathlib import Path
from tempfile import TemporaryDirectory
import unittest

from acceptance_cases import cases
from acceptance_load import latency
from acceptance_matrix import GO_RULES, REQUIREMENTS, RULES, evidence, outcome
from coverage_run import DB_TESTS, profile_counts


class AcceptanceToolsTest(unittest.TestCase):
    def test_case_ids_map_to_the_registry(self):
        ids = [name for _, name, _ in cases]
        self.assertEqual(len(ids), len(set(ids)))
        for name in ids:
            self.assertTrue(any(name == rule or name.startswith(rule + "-") for rule in RULES), name)

    def test_requirement_links_reference_registered_checks(self):
        expected = {f"FR-{i}" for i in range(1, 25)} | {f"NFR-{i}" for i in range(1, 10)}
        self.assertEqual(REQUIREMENTS.keys(), expected)
        ids = {name for _, name, _ in cases} | GO_RULES.keys()
        for requirement, (status, links, _) in REQUIREMENTS.items():
            if status == "DEFERRED":
                self.assertFalse(links, requirement)
                continue
            self.assertTrue(links, requirement)
            for link in links.split(", "):
                self.assertTrue(any(name == link or name.startswith(link + "-") for name in ids),
                                (requirement, link))

    def test_profile_merges_hits_by_statement_block(self):
        with TemporaryDirectory() as tmp:
            base = Path(tmp) / "go.cover"
            other = Path(tmp) / "app.cover"
            package = "example.com/netdosuga/gateway/"
            first = f"{package}main.go:1.1,1.2 3"
            second = f"{package}main.go:2.1,2.2 1"
            generated = f"{package}api/order.pb.go:1.1,1.2 1000 0"
            base.write_text(f"mode: atomic\n{first} 1\n{second} 0\n{generated}\n", encoding="utf-8")
            other.write_text(f"mode: atomic\n{first} 0\n{second} 4\n{generated}\n", encoding="utf-8")
            self.assertEqual(profile_counts(base, "gateway")["percent"], 75)
            self.assertEqual(profile_counts(base, "gateway", [other]),
                             {"covered": 4, "total": 4, "percent": 100, "status": "PASS"})

    def test_previous_failure_is_preserved(self):
        status = outcome("P0-ID", "functional", "P0", "file.go", "rule",
                         [{"status": "FAIL", "run_id": "first"}, {"status": "PASS", "run_id": "second"}])
        self.assertEqual(status["status"], "FAIL")

    def test_incompatible_sources_are_rejected(self):
        with TemporaryDirectory() as tmp:
            path = Path(tmp) / "acceptance.json"
            path.write_text(json.dumps({"source_sha256": "different"}), encoding="utf-8")
            with self.assertRaises(ValueError):
                evidence([path], "current")

    def test_latency_uses_nearest_rank(self):
        result = latency([4, 1, 2, 3])
        self.assertEqual((result["mean_ms"], result["p50_ms"], result["p95_ms"], result["max_ms"]),
                         (2500, 2000, 4000, 4000))


class MatrixFinancialEvidenceTest(unittest.TestCase):
    def test_parent_business_pass_cannot_prove_financial_outcomes(self):
        records = {"order-service:TestBusinessDatabase": [{"status": "PASS", "run_id": "fixture"}]}
        for name in ("N-12a", "N-13a", "N-14b"):
            priority, code, assertion, module, test = GO_RULES[name]
            self.assertEqual(outcome(name, "go", priority, code, assertion,
                                     records.get(module + ":" + test, []))["status"], "BLOCKED", name)

    def test_child_skip_and_missing_are_distinct(self):
        self.assertEqual(outcome("child", "go", "P0", "file", "assertion", []) ["status"], "BLOCKED")
        self.assertEqual(outcome("child", "go", "P0", "file", "assertion",
                                 [{"status": "SKIP", "run_id": "fixture"}])["status"], "SKIP")

    def test_bank_browser_outcomes_are_individually_critical(self):
        names = [name for suite, name, _ in cases if name.startswith("UI-sber-") or name == "UI-payment-diagnostics"]
        self.assertTrue({"UI-sber-cart-return", "UI-sber-status-UNKNOWN", "UI-sber-status-MANUAL_REVIEW",
                         "UI-sber-unsafe-link", "UI-sber-return-login", "UI-sber-legacy-mock",
                         "UI-payment-diagnostics"} <= set(names))
        for name in names:
            matching = max((key for key in RULES if name == key or name.startswith(key + "-")), key=len)
            self.assertEqual(RULES[matching][0], "P0", name)


class FailedOperationSnapshotTest(unittest.TestCase):
    def test_declined_attempt_metadata_is_checked_separately(self):
        from acceptance_negative import failed_provider_operation
        class Fixture(unittest.TestCase):
            calls = 0
            def control_order(self, status):
                return "a", "b", {"id": "fixture"}
            def snapshot(self, oid, offers):
                self.calls += 1
                payment = {"provider": "mock", "environment": "local", "status": "NOT_STARTED", "final": False}
                if self.calls > 1:
                    payment.update(status="DECLINED", final=True, attempt_number=1)
                return {"id": oid, "status": "RESERVED", "payment": payment}, (0, 1), [], []
            def order_change(self, *args, **kwargs):
                pass
        failed_provider_operation(Fixture(), ("pay", "error", 502, "MOCK_FAILED"))


class MandatoryDatabaseEvidenceTest(unittest.TestCase):
    def test_financial_children_are_mandatory_even_if_parent_passes(self):
        expected = {test for _, _, _, module, test in GO_RULES.values()
                    if module == "order-service" and "/" in test and "Database" in test.split("/")[0]}
        self.assertTrue(expected)
        self.assertTrue(expected <= DB_TESTS, expected - DB_TESTS)
        self.assertTrue(expected - {"TestBusinessDatabase"})

    def test_all_financial_children_remain_unproven_by_parent(self):
        for name, (priority, code, assertion, module, test) in GO_RULES.items():
            if "/" not in test:
                continue
            with self.subTest(name=name):
                for status in ("PASS", "SKIP"):
                    records = {module + ":" + test.split("/")[0]: [{"status": status, "run_id": "fixture"}]}
                    self.assertEqual(outcome(name, "go", priority, code, assertion,
                                             records.get(module + ":" + test, []))["status"], "BLOCKED")


class EvidenceIntegrityTest(unittest.TestCase):
    def test_failed_report_cannot_supply_passing_outcomes(self):
        with TemporaryDirectory() as tmp:
            path = Path(tmp) / "fixture.json"
            path.write_text(json.dumps({"source_sha256": "current", "run_id": "fixture", "status": "FAIL",
                                        "cases": [{"id": "F-11", "status": "PASS"}]}), encoding="utf-8")
            records = evidence([path], "current")
            self.assertEqual(records["F-11"][0]["status"], "BLOCKED")
            self.assertEqual(records["__reports__"][0]["status"], "FAIL")

    def test_failed_go_report_preserves_explicit_child_skip(self):
        with TemporaryDirectory() as tmp:
            path = Path(tmp) / "fixture.json"
            path.write_text(json.dumps({"source_sha256": "current", "run_id": "fixture", "status": "FAIL",
                                        "modules": {"order-service": {"cases": [
                                            {"test": "TestBusinessDatabase", "status": "PASS"},
                                            {"test": "TestBusinessDatabase/child", "status": "SKIP"}]}}}), encoding="utf-8")
            records = evidence([path], "current")
            self.assertEqual(records["order-service:TestBusinessDatabase/child"][0]["status"], "SKIP")
            self.assertEqual(records["order-service:TestBusinessDatabase"][0]["status"], "BLOCKED")
            self.assertEqual(outcome("REPORT-integrity", "evidence", "P0", "file", "rule",
                                     records["__reports__"])["status"], "FAIL")

    def test_trace_export_excludes_tags_logs_and_uncontrolled_names(self):
        from acceptance_observe import safe_trace_tree
        trace = {"traceID": "1" * 32, "processes": {"p1": {"serviceName": "orders-service"}}, "spans": [
            {"processID": "p1", "operationName": "payment.reconcile", "spanID": "2" * 16,
             "duration": 12, "references": [{"traceID": "1" * 32, "spanID": "3" * 16}],
             "tags": [{"key": "Cookie", "value": "synthetic-secret"}], "logs": ["synthetic-secret"]},
            {"processID": "p1", "operationName": "/orders/private-id", "spanID": "4" * 16, "duration": 1}]}
        exported = safe_trace_tree(trace)
        self.assertEqual(len(exported["spans"]), 1)
        serialized = json.dumps(exported)
        for forbidden in ("synthetic-secret", "Cookie", "tags", "logs", "private-id"):
            self.assertNotIn(forbidden, serialized)


class DirectSqlIsolationTest(unittest.TestCase):
    def stack(self, suite="functional"):
        from acceptance_run import Stack
        return Stack("sql-fixture", Path("unused-sql-fixture"), suite=suite)

    def test_foreign_container_is_rejected(self):
        from unittest.mock import patch
        import acceptance_run
        stack = self.stack()
        stack.ports = {}
        with patch.object(stack, "dc", return_value="a" * 64), patch.object(acceptance_run, "command", return_value=json.dumps({"labels": {"com.docker.compose.project": "foreign", "com.docker.compose.service": "pg-a"},
                 "running": True})):
            with self.assertRaises(ValueError):
                stack.refresh_urls()
        self.assertIsNone(stack.sql_container)

    def test_faults_and_explicit_targets_keep_compose(self):
        from unittest.mock import patch
        for suite, target, primary in (("faults", None, "pg-a"), ("all", None, "pg-a"),
                                       ("functional", "pg-a", "pg-a"), ("functional", None, "pg-b")):
            with self.subTest(suite=suite, target=target, primary=primary):
                stack = self.stack(suite)
                stack.primary, stack.sql_container = primary, "a" * 64
                with patch.object(stack, "dc", return_value="1") as compose, patch("acceptance_run.command") as direct:
                    self.assertEqual(stack.sql("SELECT 1", target), "1")
                    compose.assert_called_once()
                    direct.assert_not_called()

    def test_direct_sql_runs_once_without_retry(self):
        from unittest.mock import patch
        stack = self.stack()
        stack.sql_container = "a" * 64
        with patch.object(stack, "dc") as compose, patch("acceptance_run.command", side_effect=RuntimeError("fixture")) as direct:
            with self.assertRaises(RuntimeError):
                stack.sql("SELECT 1")
            direct.assert_called_once()
            self.assertEqual(direct.call_args.args[0][:4], ["docker", "exec", "-i", "a" * 64])
            compose.assert_not_called()


class MatrixGateReportTest(unittest.TestCase):
    def test_gate_writes_failed_report_with_child_skip_and_reason(self):
        import acceptance_matrix
        from unittest.mock import patch
        with TemporaryDirectory() as tmp:
            source, output = Path(tmp) / "go.json", Path(tmp) / "matrix.json"
            source.write_text(json.dumps({"source_sha256": "fixture", "run_id": "fixture", "status": "FAIL",
                                          "modules": {"order-service": {"cases": [
                                              {"test": GO_RULES["N-12a"][-1], "status": "SKIP"},
                                              {"test": "TestBusinessDatabase", "status": "PASS"}]}}}), encoding="utf-8")
            with patch.object(acceptance_matrix, "source_hash", return_value="fixture"), patch("sys.argv", [
                    "acceptance_matrix.py", str(source), "--gate", "--output", str(output)]):
                self.assertEqual(acceptance_matrix.main(), 1)
            result = json.loads(output.read_text(encoding="utf-8"))
            self.assertEqual(next(row for row in result["outcomes"] if row["id"] == "N-12a")["status"], "SKIP")
            self.assertEqual(result["invalid_reports"][0]["reason"], "report_not_successful")
            self.assertEqual(result["logic_status"], "FAIL")


class RequiredRunEvidenceTest(unittest.TestCase):
    def test_all_business_passes_cannot_replace_required_runs_and_coverage(self):
        import acceptance_matrix
        from unittest.mock import patch
        with TemporaryDirectory() as tmp:
            source, output = Path(tmp) / "fixture.json", Path(tmp) / "matrix.json"
            modules = {}
            for _, _, _, module, test in GO_RULES.values():
                modules.setdefault(module, {"cases": []})["cases"].append({"test": test, "status": "PASS"})
            source.write_text(json.dumps({"source_sha256": "fixture", "run_id": "same-run", "status": "PASS",
                                          "suite": "functional", "cases": [{"id": name, "status": "PASS"} for _, name, _ in cases],
                                          "modules": modules}), encoding="utf-8")
            with patch.object(acceptance_matrix, "source_hash", return_value="fixture"), patch("sys.argv", [
                    "matrix", str(source), str(source), "--gate", "--output", str(output)]):
                self.assertEqual(acceptance_matrix.main(), 1)
            result = json.loads(output.read_text(encoding="utf-8"))
            self.assertEqual(result["logic_status"], "PASS")
            missing = {row["id"] for row in result["evidence_checks"] if row["status"] != "PASS"}
            self.assertTrue({"RUN-functional-twice", "RUN-browser-chrome", "RUN-browser-edge", "RUN-browser-yandex",
                             "COVERAGE-javascript", "COVERAGE-go"} <= missing)

    def test_unknown_status_cannot_be_pass(self):
        self.assertNotEqual(outcome("fixture", "functional", "P0", "file", "assertion",
                                    [{"status": "UNKNOWN", "run_id": "fixture"}])["status"], "PASS")


class SafeTraceCompletenessTest(unittest.TestCase):
    def test_six_services_and_protocol_operations_survive_export(self):
        from acceptance_observe import safe_trace_tree
        operations = {
            "api-gateway": "POST /api/v1/shop/orders/{id}/pay", "orders-service": "netdosuga.demo.v1.OrderService/Shop",
            "identity-service": "GET /v1/session", "payment-mock": "operation.payment",
            "notification-worker": "business event consume", "mail-mock": "POST /mock/business-emails"}
        actual = {"traceID": "1" * 32, "processes": {}, "spans": []}
        for index, (service, operation) in enumerate(operations.items(), 1):
            actual["processes"][str(index)] = {"serviceName": service}
            actual["spans"].append({"processID": str(index), "operationName": operation,
                                    "spanID": f"{index:016x}", "duration": 1})
        exported = safe_trace_tree(actual)
        self.assertEqual({row["service"] for row in exported["spans"]}, set(operations))


class RequiredEvidenceBoundaryTest(unittest.TestCase):
    def documents(self):
        from acceptance_run import GO_MODULES
        def run(suite, run_id):
            return {"suite": suite, "run_id": run_id, "status": "PASS",
                    "cases": [{"id": name, "status": "PASS"} for group, name, _ in cases if group == suite]}
        reports = [run("functional", "functional-1"), run("functional", "functional-2")]
        for browser in ("chrome", "edge", "yandex"):
            report = run("browser", browser)
            report["observations"] = {"browser": {"name": browser, "version": "143.0.1.0"}}
            reports.append(report)
        reports[-1]["javascript"] = {"covered": 85, "total": 100}
        modules = {module: {"status": "PASS", "coverage": {"status": "PASS", "covered": 85, "total": 100},
                            "cases": [{"test": "TestFixture", "status": "PASS"}]} for module in GO_MODULES}
        modules["order-service"]["cases"].extend({"test": test, "status": "PASS"} for test in DB_TESTS)
        reports.append({"run_id": "go", "status": "PASS", "modules": modules,
                        "overall": {"covered": 510, "total": 600}, "missing_db_tests": []})
        return reports

    def checks(self, reports):
        from acceptance_matrix import required_evidence
        return {row["id"]: row["status"] for row in required_evidence(reports)}

    def test_exact_thresholds_and_three_browsers_suffice_without_chromium(self):
        self.assertEqual(set(self.checks(self.documents()).values()), {"PASS"})

    def test_duplicate_functional_run_does_not_count_twice(self):
        reports = self.documents()
        reports[1] = reports[0]
        self.assertEqual(self.checks(reports)["RUN-functional-twice"], "FAIL")

    def test_partial_browser_or_missing_version_is_not_complete(self):
        for change in ("partial", "version", "skip", "unknown"):
            reports = self.documents()
            browser = reports[2]
            if change == "partial":
                browser["cases"].pop()
            elif change == "version":
                browser["observations"]["browser"].pop("version")
            else:
                browser["cases"][0]["status"] = "SKIP" if change == "skip" else "UNKNOWN"
            self.assertEqual(self.checks(reports)["RUN-browser-chrome"], "FAIL", change)

    def test_go_missing_module_skip_low_module_and_weighted_total_fail(self):
        for change in ("module", "skip", "module_coverage", "overall", "missing_db"):
            reports = self.documents()
            go = reports[-1]
            if change == "module":
                go["modules"].pop("gateway")
            elif change == "skip":
                go["modules"]["gateway"]["cases"][0]["status"] = "SKIP"
            elif change == "module_coverage":
                go["modules"]["gateway"]["coverage"]["covered"] = 84
            elif change == "overall":
                go["overall"]["covered"] = 509
            else:
                go["missing_db_tests"] = ["TestFixture"]
            self.assertEqual(self.checks(reports)["COVERAGE-go"], "FAIL", change)

    def test_javascript_below_threshold_or_missing_fails(self):
        reports = self.documents()
        reports[-2]["javascript"]["covered"] = 84
        self.assertEqual(self.checks(reports)["COVERAGE-javascript"], "FAIL")
        reports[-2].pop("javascript")
        self.assertEqual(self.checks(reports)["COVERAGE-javascript"], "BLOCKED")


class AttemptHistoryEvidenceTest(unittest.TestCase):
    child = "TestSberAttemptHistoryDatabase/second_attempt_refund_preserves_first_reversed_attempt"

    def test_child_is_unique_mandatory_and_parent_does_not_prove_it(self):
        self.assertIn(self.child, DB_TESTS)
        bindings = [(name, rule) for name, rule in GO_RULES.items() if rule[3:] == ("order-service", self.child)]
        self.assertEqual(len(bindings), 1)
        name, (priority, code, assertion, module, test) = bindings[0]
        records = {"order-service:TestSberAttemptHistoryDatabase": [{"status": "PASS", "run_id": "fixture"}]}
        self.assertEqual(outcome(name, "go", priority, code, assertion,
                                 records.get(module + ":" + test, []))["status"], "BLOCKED")
        self.assertEqual(outcome(name, "go", priority, code, assertion,
                                 [{"status": "SKIP", "run_id": "fixture"}])["status"], "SKIP")

    def test_new_child_missing_or_skipped_fails_go_evidence(self):
        self.assertIn(self.child, DB_TESTS)
        fixture = RequiredEvidenceBoundaryTest()
        for status in (None, "SKIP"):
            with self.subTest(status=status):
                documents = fixture.documents()
                rows = documents[-1]["modules"]["order-service"]["cases"]
                if status is None:
                    rows[:] = [row for row in rows if row["test"] != self.child]
                else:
                    next(row for row in rows if row["test"] == self.child)["status"] = status
                self.assertEqual(fixture.checks(documents)["COVERAGE-go"], "FAIL")


class RawNumericAcceptanceTest(unittest.TestCase):
    def test_numeric_cases_send_exact_raw_literals_without_float_conversion(self):
        from acceptance_negative import raw_numeric_fields
        class Fixture(unittest.TestCase):
            raw = None
            def actors(self, *args):
                pass
            def offer(self):
                return "fixture-offer"
            def cart_item(self, *args):
                pass
            def stock(self, *args):
                return (2,)
            def update_fields(self, **fields):
                return {"title": "Fixture", "description": "Fixture description", "city": "Fixture",
                        "category": "Fixture", **fields}
            def shop(self, path, method="GET", body=None, **options):
                if method != "GET":
                    self.assertIsInstance(body, bytes)
                    self.assertEqual(options["expected"], 400)
                    self.raw = body
                    return {}
                return {"cart": {"items": [{"quantity": 1}], "total_cents": 150000},
                        "offers": [{"price_cents": 150000, "capacity": 2, "available": 2}], "orders": []}
        for field, literal in (("quantity", b"1.0000000000000001"), ("price_cents", b"199.00000000000001"),
                               ("capacity", b"2.0000000000000001"), ("capacity", b"null")):
            with self.subTest(field=field, literal=literal):
                fixture = Fixture()
                raw_numeric_fields(fixture, (field, literal))
                self.assertIn(b'"' + field.encode() + b'":' + literal, fixture.raw)


class RollbackOutcomeEvidenceTest(unittest.TestCase):
    def test_cancel_before_issue_and_automatic_issue_have_explicit_distinct_rules(self):
        names = {"N-12b-payment-rollback", "N-12b-auto-recovery"}
        self.assertTrue(names <= {name for _, name, _ in cases})
        self.assertTrue(names <= RULES.keys())
        self.assertNotEqual(RULES["N-12b-payment-rollback"][2], RULES["N-12b-auto-recovery"][2])
        for name in names:
            self.assertEqual(RULES[name][0], "P0")


class AcceptanceSqlBatchingTest(unittest.TestCase):
    def test_snapshot_matches_legacy_values_and_uses_one_sql(self):
        from acceptance_cases import Scenario
        from unittest.mock import Mock
        from copy import deepcopy
        for effects, events in (([], []), (
                [{"kind": "payment", "amount_cents": 390000, "result": {"mock": True, "nested": {"amount_cents": 390000}}},
                 {"kind": "refund", "amount_cents": 390000, "result": {"refund_id": "fixture", "cancelled": False}}],
                [{"event_id": "event-a"}, {"event_id": "event-b"}])):
            with self.subTest(empty=not effects):
                class Stack:
                    calls = 0
                    stock = [{"id": "a", "available": 0}, {"id": "b", "available": 1}]
                    def rows(self, query):
                        self.calls += 1
                        if "business_outbox" in query:
                            return deepcopy(events)
                        return deepcopy(effects if "payment_mock.effects" in query else self.stock)
                    def sql(self, query):
                        self.calls += 1
                        for table in ("business_outbox", "business_offers", "payment_mock.effects"):
                            assert table in query
                        return json.dumps({"stock": self.stock, "effects": effects,
                                           "events": [event["event_id"] for event in events]})
                stack = Stack()
                scenario = Scenario("fixture", lambda _: None, stack)
                scenario.shop = Mock(return_value={"order": {"id": "fixture", "total_cents": 390000, "tickets": []}})
                offers = ("b", "a", "b")
                order = scenario.shop("orders/fixture", actor="c1")["order"]
                old_events = [event["event_id"] for event in scenario.events("fixture")]
                legacy = order, scenario.stock(*offers), scenario.effects("fixture"), old_events
                self.assertEqual(stack.calls, 3)
                stack.calls = 0
                actual = scenario.snapshot("fixture", offers)
                self.assertEqual(actual, legacy)
                self.assertIs(type(actual[1]), tuple)
                self.assertIs(type(actual[2]), list)
                self.assertIs(type(actual[3]), list)
                if actual[2]:
                    self.assertIs(type(actual[2][0]["amount_cents"]), int)
                    self.assertIs(actual[2][0]["result"]["mock"], True)
                    self.assertIs(actual[2][1]["result"]["cancelled"], False)
                self.assertEqual(stack.calls, 1)

    def test_control_cart_groups_actor_setup_and_preserves_api_sequence(self):
        from acceptance_cases import Scenario
        from unittest.mock import Mock
        class Stack:
            def __init__(self):
                self.queries = []
            def sql(self, query):
                self.queries.append(query)
                return ""
        stack = Stack()
        scenario = Scenario("fixture", lambda _: None, stack)
        scenario.cart_item = Mock()
        offers = scenario.control_cart()
        self.assertEqual(len(stack.queries), 3)
        self.assertEqual(set(scenario.actor_ids), {"c1", "v1", "v2"})
        self.assertEqual(len([query for query in stack.queries if "INSERT INTO identity.users" in query]), 1)
        self.assertEqual(len([query for query in stack.queries if "INSERT INTO business_offers" in query]), 2)
        self.assertEqual(scenario.cart_item.call_args_list[0].args, (offers[0], 2, "c1"))
        self.assertEqual(scenario.cart_item.call_args_list[1].args, (offers[1], 1, "c1"))


class ApplicationCoverageEvidenceTest(unittest.TestCase):
    def run_until_docker_boundary(self, report):
        import coverage_run
        from unittest.mock import patch
        with TemporaryDirectory() as tmp:
            root = Path(tmp)
            app = root / "app"
            app.mkdir()
            (app / "acceptance.json").write_text(json.dumps({"source_sha256": "fixture", **report}), encoding="utf-8")
            with patch.object(coverage_run, "PLATFORM", root), patch.object(coverage_run, "source_hash", return_value="fixture"), \
                    patch.object(coverage_run, "command", side_effect=RuntimeError("fixture_docker_boundary")) as docker, \
                    patch("builtins.print"), patch("sys.argv", ["coverage_run", "--app-run", str(app)]):
                self.assertEqual(coverage_run.main(), 1)
            result_path, = root.glob("test-results/*/go-coverage.json")
            return docker.call_count, json.loads(result_path.read_text(encoding="utf-8"))

    def test_failed_or_skipped_app_run_is_rejected_before_docker(self):
        for changes in ({"status": "FAIL"}, {"cleanup_error": "fixture"},
                        {"cases": [{"id": "fixture", "status": "FAIL"}]},
                        {"cases": [{"id": "fixture", "status": "SKIP"}]}):
            with self.subTest(changes=changes):
                count, report = self.run_until_docker_boundary({"status": "PASS", "cases": [{"id": "fixture", "status": "PASS"}], **changes})
                self.assertEqual(count, 0)
                self.assertIn("incompatible application coverage source", report["error"])

    def test_missing_empty_or_incomplete_selected_app_cases_are_rejected(self):
        fixtures = (
            {"status": "PASS"},
            {"status": "PASS", "cases": []},
            {"status": "PASS", "selected": ["first", "missing"], "cases": [{"id": "first", "status": "PASS"}]},
            {"status": "PASS", "selected": ["first"], "cases": [{"id": "first", "status": "PASS"}, {"id": "extra", "status": "PASS"}]},
        )
        for fixture in fixtures:
            with self.subTest(fixture=fixture):
                count, report = self.run_until_docker_boundary(fixture)
                self.assertEqual(count, 0)
                self.assertIn("incompatible application coverage source", report["error"])

    def test_selected_partial_suite_pass_reaches_existing_docker_boundary(self):
        count, report = self.run_until_docker_boundary({"status": "PASS", "selected": ["selected-case"],
                                                       "cases": [{"id": "selected-case", "status": "PASS"}]})
        self.assertEqual(count, 1)
        self.assertEqual(report["error"], "fixture_docker_boundary")

    def test_successful_app_run_reaches_existing_docker_boundary(self):
        count, report = self.run_until_docker_boundary({"status": "PASS", "cases": [{"id": "fixture", "status": "PASS"}]})
        self.assertEqual(count, 1)
        self.assertEqual(report["error"], "fixture_docker_boundary")


class RefundUnresolvedStatusEvidenceTest(unittest.TestCase):
    children = (
        "stale_created_and_processing_reach_manual_then_read_only_refund_confirmation",
        "nonfinal_declined_reaches_manual_then_read_only_refund_confirmation",
        "alternating_errors_and_stale_pending_reach_manual_then_read_only_refund_confirmation",
    )

    def test_each_child_is_mandatory_and_missing_or_skip_cannot_pass(self):
        fixture = RequiredEvidenceBoundaryTest()
        for child in self.children:
            test = "TestSberRefundUnresolvedStatusDatabase/" + child
            with self.subTest(child=child):
                self.assertTrue(test in DB_TESTS)
                bindings = [(name, rule) for name, rule in GO_RULES.items() if rule[3:] == ("order-service", test)]
                self.assertEqual(len(bindings), 1)
                name, (priority, code, assertion, module, _) = bindings[0]
                self.assertEqual(priority, "P0")
                self.assertEqual(outcome(name, "go", priority, code, assertion, [
                    {"status": "SKIP", "run_id": "fixture"}])["status"], "SKIP")
                self.assertEqual(outcome(name, "go", priority, code, assertion, [])["status"], "BLOCKED")
                for status in (None, "SKIP"):
                    documents = fixture.documents()
                    rows = documents[-1]["modules"]["order-service"]["cases"]
                    if status is None:
                        rows[:] = [row for row in rows if row["test"] != test]
                    else:
                        next(row for row in rows if row["test"] == test)["status"] = status
                    rows.append({"test": "TestSberRefundUnresolvedStatusDatabase", "status": "PASS"})
                    self.assertEqual(fixture.checks(documents)["COVERAGE-go"], "FAIL")
