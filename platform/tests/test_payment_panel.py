"""Actual smoke/business checks with local Prometheus and HTTP fixtures only."""
import ast
import io
import json
import math
from pathlib import Path
from types import SimpleNamespace
import unittest
from unittest.mock import patch
import urllib.parse
import urllib.request


EXPRESSION = 'histogram_quantile(0.95, sum by (le, provider) (rate(netdosuga_payment_confirmation_delay_seconds_bucket[5m])))'
BUCKETS = [{'metric': {'le': value, 'provider': 'mock'}, 'value': [0, '0']} for value in ('0.1', '0.5', '1', '2', '5', '10', '30', '60', '300', '900', '+Inf')]
PROMETHEUS_BUCKETS = [{'metric': {'le': value, 'provider': 'mock'}, 'value': [0, '0']} for value in ('0.1', '0.5', '1.0', '2.0', '5.0', '10.0', '30.0', '60.0', '300.0', '900.0', '+Inf')]


def definitions(script):
    tree = ast.parse((Path(__file__).parent / script).read_text(encoding='utf-8'))
    return tree


class TestPaymentPanel(unittest.TestCase):
    def smoke_query(self, value='NaN', buckets=BUCKETS, panel_id=16):
        tree = definitions('smoke.py')
        query = next(node for node in ast.walk(tree) if isinstance(node, ast.FunctionDef) and node.name == 'query_panel')

        def request(url, *args, **kwargs):
            if url.endswith('/api/v1/demo/orders'):
                return 200, {}
            expression = urllib.parse.parse_qs(urllib.parse.urlsplit(url).query)['query'][0]
            series = buckets if expression == 'netdosuga_payment_confirmation_delay_seconds_bucket' else [{'value': [0, value]}]
            return 200, {'status': 'success', 'data': {'result': series}}

        namespace = {'request': request, 'urllib': SimpleNamespace(parse=urllib.parse), 'math': math, 'panel': {'id': panel_id}, 'expression': EXPRESSION}
        exec(compile(ast.Module(body=[query], type_ignores=[]), '<local-smoke-fixture>', 'exec'), namespace)
        return namespace['query_panel']()

    def test_smoke_checks_buckets_before_business_observations(self):
        result = self.smoke_query()
        self.assertEqual(result['confirmation_check'], 'business.py:payment_confirmation_delay_panel_after_real_payment')
        self.assertTrue(result['bucket_series'])

    def test_smoke_accepts_prometheus_decimal_bucket_boundaries(self):
        result = self.smoke_query(buckets=PROMETHEUS_BUCKETS)
        self.assertTrue(result['bucket_series'])

    def test_smoke_rejects_missing_nan_or_wrong_bucket_boundaries(self):
        for values in (PROMETHEUS_BUCKETS[:-1], PROMETHEUS_BUCKETS[:-2] + PROMETHEUS_BUCKETS[-1:], [{'metric': {'le': 'NaN'}, 'value': [0, '0']}] + PROMETHEUS_BUCKETS, [{'metric': {'le': '4.0'}, 'value': [0, '0']}] + PROMETHEUS_BUCKETS):
            with self.subTest(), self.assertRaises((AssertionError, ValueError)):
                self.smoke_query(buckets=values)
        with self.assertRaises(AssertionError):
            self.smoke_query(buckets=[{**row, 'value': [0, 'NaN']} for row in PROMETHEUS_BUCKETS])
        with self.assertRaises(AssertionError):
            self.smoke_query(buckets=BUCKETS + [{'metric': {'le': '+Inf', 'provider': 'sber'}, 'value': [0, '0']}])

    def test_smoke_keeps_other_panels_strict_and_rejects_missing_buckets(self):
        with self.assertRaises(AssertionError):
            self.smoke_query(panel_id=1)
        with self.assertRaises(AssertionError):
            self.smoke_query(buckets=[])

    def test_smoke_failure_step_is_allowlisted(self):
        tree = definitions('smoke.py')
        nodes = [node for node in tree.body if isinstance(node, ast.FunctionDef) and node.name == 'eventually' or isinstance(node, ast.Assign) and any(isinstance(target, ast.Name) and target.id in ('ACTIVE_STEP', 'FAILURE_STEPS') for target in node.targets)]
        clock = {'now': 0}
        namespace = {'REPORT': {'checks': {}}, 'time': SimpleNamespace(monotonic=lambda: clock['now'], sleep=lambda _: clock.update(now=clock['now']+1))}
        exec(compile(ast.Module(body=nodes, type_ignores=[]), '<local-smoke-fixture>', 'exec'), namespace)
        for name, expected in (('dashboard_panel_16', 'dashboard_panel_16'), ('untrusted-step', None)):
            clock['now'] = 0
            with self.assertRaises(AssertionError):
                namespace['eventually'](name, lambda: False, timeout=1)
            self.assertEqual(namespace['ACTIVE_STEP'], expected)

    def business_check(self, values, unavailable=False, configured=True):
        tree = definitions('business.py')
        function = next((node for node in tree.body if isinstance(node, ast.FunctionDef) and node.name == 'check_payment_confirmation_panel'), None)
        self.assertTrue(function is not None, 'business payment confirmation panel check is missing')
        clock = {'now': 0, 'queries': 0, 'requests': 0}

        def open_request(request, **kwargs):
            clock['requests'] += 1
            self.assertTrue(bool(request.get_header('Authorization')), 'Grafana request must authenticate')
            if unavailable and clock['requests'] == 1:
                raise OSError('local Grafana startup fixture')
            if '/dashboards/' in request.full_url:
                data = {'meta': {'provisioned': True}, 'dashboard': {'panels': [{'id': 16, 'targets': [{'expr': EXPRESSION}]}]}}
            else:
                value = values[min(clock['queries'], len(values)-1)]
                clock['queries'] += 1
                data = {'status': 'success', 'data': {'result': [{'value': [0, value]}]}}
            response = io.BytesIO(json.dumps(data).encode())
            response.status = 200
            return response

        namespace = {}
        imports = [node for node in tree.body if isinstance(node, (ast.Import, ast.ImportFrom))]
        check = next(node for node in tree.body if isinstance(node, ast.FunctionDef) and node.name == 'check')
        exec(compile(ast.Module(body=imports + [check, function], type_ignores=[]), '<local-business-fixture>', 'exec'), namespace)
        namespace['REPORT'] = {'checks': []}
        with patch.dict('os.environ', {'GRAFANA_ADMIN_PASSWORD': 'local-fixture-password'} if configured else {}, clear=True), patch('urllib.request.urlopen', open_request), patch('time.monotonic', lambda: clock['now']), patch('time.sleep', lambda _: clock.update(now=clock['now']+1)):
            namespace['check_payment_confirmation_panel']()
        return clock, namespace['REPORT']

    def test_business_waits_for_grafana_and_finite_positive_confirmation(self):
        clock, report = self.business_check(['NaN', '0', '0.25'], unavailable=True)
        self.assertEqual(clock['queries'], 3)
        self.assertTrue(any(row['name'] == 'payment_confirmation_delay_panel_after_real_payment' for row in report['checks']))

    def test_business_rejects_nan_zero_and_missing_credentials(self):
        for value in ('NaN', '+Inf', '-Inf', '0'):
            with self.subTest(value=value), self.assertRaises(AssertionError):
                self.business_check([value])
        with self.assertRaises(KeyError):
            self.business_check(['0.25'], configured=False)


if __name__ == '__main__':
    unittest.main()
