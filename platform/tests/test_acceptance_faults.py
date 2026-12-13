"""Local regressions for fault-test ordering and authenticated polling."""
from contextlib import nullcontext
import unittest
from unittest.mock import Mock, patch

import acceptance_faults as faults

class FaultFixtureTests(unittest.TestCase):
    def scenario(self):
        t = unittest.TestCase()
        t.prefix = 'fixture-key'
        t.base = 'fixture://no-network'
        t.tokens = {'c1':'fixture-session'}
        t.actor_ids = {'c1':'fixture-customer'}
        t.name = 'H-01-orders'
        t.stack = Mock(observations={})
        t.control_cart = Mock(return_value=('a','b'))
        t.stock = Mock(return_value=(0,1))
        t.events = Mock(return_value=[{}])
        return t

    def run_ha(self, read_failure=None, checkout_failure=False, transition_status=502, transition_body=None):
        self.down = False
        self.log_reads = self.strict_reads = self.checkouts = 0
        self.keys = []
        t = self.scenario()
        marker = "Server grpc/a ('order-a') is DOWN\n"
        irrelevant = 'Server grpc/a2 is DOWN\nServer health/a is DOWN\n' 
        def logs(*args, **kwargs):
            self.log_reads += 1
            # One stale event must not release the gate on its first poll.
            if self.log_reads >= 3:
                self.down = True
            return irrelevant + marker * (2 if self.down else 1)
        t.stack.dc.side_effect = logs
        def request(url, method='GET', body=None, headers=None, **kwargs):
            self.assertTrue(kwargs.get('raw'))
            if method == 'POST':
                self.keys.append(headers['Idempotency-Key'])
                return transition_status, transition_body if transition_body is not None else b"<html>HAProxy error</html>", {}
            if self.down:
                self.strict_reads += 1
                if self.strict_reads == 1 and read_failure:
                    return read_failure, b'', {}
            return 200, b'', {'X-Order-Instance':'orders-service-b'}
        def checkout(**kwargs):
            self.assertTrue(self.down, 'survivor read is insufficient evidence of exclusion')
            self.keys.append(kwargs['key'])
            self.checkouts += 1
            if checkout_failure and self.checkouts == 1:
                raise AssertionError('POST HTTP504')
            return {'id':'fixture-order'}
        t.checkout = Mock(side_effect=checkout)
        def rows(query):
            self.assertIn("customer_id='fixture-customer'", query)
            self.assertIn("idempotency_key='fixture-key'", query)
            return [{'id':'fixture-order', 'status':'RESERVED'}]
        t.rows = Mock(side_effect=rows)
        def until(probe, *_):
            for _ in range(3):
                if probe():
                    return True
            raise AssertionError('no fresh DOWN')
        with patch.object(faults, 'stopped', side_effect=lambda *a: nullcontext()), \
             patch.object(faults, 'request', side_effect=request), patch.object(faults, 'until', side_effect=until):
            faults.loses_replica(t, ('order-a','X-Order-Instance','orders-service-b','grpc-router','grpc/a'))
        self.assertEqual(self.keys, ['fixture-key'] * 3)
        self.assertEqual(self.strict_reads, 2)
        self.assertEqual(self.checkouts, 2)
        t.rows.assert_called_once()
        t.stock.assert_called_once_with('a','b')
        t.events.assert_called_once_with('fixture-order','order.created')
        return t

    def test_waits_for_fresh_down_and_resolves_one_key(self):
        for status in (502,503,504):
            with self.subTest(status=status):
                t = self.run_ha(transition_status=status)
                self.assertEqual(self.log_reads, 3)
                self.assertEqual(t.stack.observations[t.name]['transition_attempts'][1]['http_status'], status)

    def test_first_post_down_read_error_is_not_hidden_by_second_response(self):
        for status in (502,504):
            with self.subTest(status=status), self.assertRaises(AssertionError):
                self.run_ha(read_failure=status)
            self.assertEqual(self.strict_reads, 1)
            self.assertEqual(self.checkouts, 0)

    def test_first_post_down_checkout_error_is_not_retried(self):
        with self.assertRaises(AssertionError):
            self.run_ha(checkout_failure=True)
        self.assertEqual(self.checkouts, 1)

    def test_unexpected_transition_status_is_not_swallowed(self):
        with self.assertRaises(AssertionError):
            self.run_ha(transition_status=401)
        self.assertFalse(self.down)

    def test_successful_mutation_with_invalid_json_is_not_swallowed(self):
        with self.assertRaises(ValueError):
            self.run_ha(transition_status=201)
        self.assertFalse(self.down)

    def test_successful_transition_checkout_matches_resolved_order(self):
        import json
        body = json.dumps({'demo':True, 'trace_id':'a'*32, 'order':{'id':'fixture-order'}}).encode()
        self.run_ha(transition_status=201, transition_body=body)
        body = json.dumps({'demo':True, 'trace_id':'a'*32, 'order':{'id':'different-order'}}).encode()
        with self.assertRaises(AssertionError):
            self.run_ha(transition_status=201, transition_body=body)
        self.assertEqual(self.checkouts, 1)

    def test_recovery_gets_keep_customer_session(self):
        class AuthenticatedGetReached(Exception):
            pass
        for action in ('pay','cancel','auto'):
            with self.subTest(action=action):
                t = self.scenario()
                t.control_order = Mock(return_value=('a','b',{'id':'fixture-order','tickets':[{'offer_id':'a'}]}))
                t.order_change = Mock(return_value={})
                t.effects = Mock(return_value=[{'kind':'payment','amount_cents':390000}])
                t.redeem = Mock()
                t.sql = Mock(return_value='PAID' if action == 'auto' else '1')
                gets = []
                def shop(path, **kwargs):
                    self.assertEqual(kwargs.get('actor'), 'c1')
                    gets.append(path)
                    if action == 'auto' and len(gets) == 1:
                        return {'order':{'id':'fixture-order'}}
                    raise AuthenticatedGetReached()
                t.shop = shop
                with patch.object(faults,'reject_write', side_effect=lambda *a: nullcontext()), \
                     patch.object(faults,'until', side_effect=lambda probe,*a: probe()), \
                     patch.object(faults,'assert_paid'), self.assertRaises(AuthenticatedGetReached):
                    if action == 'auto':
                        faults.failed_payment_commit_auto_recovery(t)
                    else:
                        faults.failed_commit(t,action)
                self.assertEqual(len(gets), 2 if action == 'auto' else 1)

if __name__ == '__main__':
    unittest.main()
