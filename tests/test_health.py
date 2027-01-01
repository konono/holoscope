from unittest.mock import MagicMock, patch

import pytest
import requests

from holoscope.core import Holoscope
from holoscope.health import HealthMonitor, find_problem
from holoscope.notifier import DiscordNotifier


class FakeTable:
    def __init__(self):
        self.item = None

    def get_item(self, Key):
        return {'Item': self.item} if self.item else {}

    def update_item(self, Key, UpdateExpression, ExpressionAttributeValues):
        assert UpdateExpression == 'set ' + ', '.join(f'{k[1:]}={k}' for k in ExpressionAttributeValues)
        self.item = {**(self.item or {}), **Key,
                     **{k[1:]: v for k, v in ExpressionAttributeValues.items()}}


@pytest.fixture
def monitor(config):
    m = HealthMonitor(config, MagicMock())
    m.table = FakeTable()
    return m


def test_notifies_only_on_transition(monitor):
    for count in (160, 0, 0, 0, 150, 155):
        monitor.report(find_problem(count, monitor.baseline), count)
    messages = [c.args[0] for c in monitor.notifier.send.call_args_list]
    assert len(messages) == 2
    assert '異常' in messages[0] and '復旧' in messages[1]


def test_sharp_drop_is_abnormal_and_baseline_is_kept(monitor):
    for count in (160, 20, 25):
        monitor.report(find_problem(count, monitor.baseline), count)
    assert monitor.notifier.send.call_count == 1
    assert monitor.table.item['program_count'] == 160


def test_alert_is_retried_when_sending_failed(monitor):
    monitor.notifier.send.return_value = False
    monitor.report('x', 0)
    monitor.report('x', 0)
    assert monitor.notifier.send.call_count == 2


def test_error_is_reported_and_raised(config):
    with patch.object(Holoscope, '_load', side_effect=ValueError('secret')), \
            patch('holoscope.core.DiscordNotifier') as notifier:
        with pytest.raises(ValueError):
            Holoscope(config).run()
    message = notifier.return_value.send.call_args.args[0]
    assert 'ValueError' in message and 'secret' not in message


def test_discord_failure_does_not_leak_url(caplog):
    url = 'https://discord.example/secret'
    with patch('holoscope.notifier.requests.post', side_effect=requests.ConnectionError(url)):
        assert DiscordNotifier(url).send('x') is False
    assert 'secret' not in caplog.text


def test_fallback_is_limited_to_once_an_hour(monitor):
    with patch('holoscope.health.time.time', side_effect=[10000, 10900, 13600]):
        assert [monitor.claim_fallback() for _ in range(3)] == [True, False, True]
