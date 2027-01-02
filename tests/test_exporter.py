from unittest.mock import MagicMock, patch

import arrow
import pytest

from holoscope import utils
from holoscope.datamodel import DiscordConfiguration, LiveEvent
from holoscope.exporter_plugin import google_calendar
from holoscope.utils import GoogleCalendarUtils


def live(video_id='v1', start=None, actual=None, end=None, collaborate=(), actor='猫又おかゆ', title='T'):
    details = {'scheduledStartTime': (start or arrow.utcnow().shift(hours=5)).floor('second').isoformat()}
    if actual:
        details['actualStartTime'] = actual.isoformat()
    if end:
        details['actualEndTime'] = end.isoformat()
    return LiveEvent({'id': video_id, 'liveStreamingDetails': details,
                      'snippet': {'title': title, 'channelId': 'c', 'channelTitle': 'Ch'}},
                     actor, list(collaborate))


def run(config, live_events, registered=(), extra_items=()):
    """registered を登録済みのカレンダーに live_events を反映し、(API, 送信した通知) を返す"""
    config.discord = DiscordConfiguration(webhook_url='https://discord.example/x')
    service = MagicMock()
    with patch('holoscope.utils.TokenManager'), patch('holoscope.utils.build', return_value=service):
        calendar = GoogleCalendarUtils(config)
        items = [{'id': f'cal-{e.id}', **calendar._create_event_data(e)} for e in registered]
        service.events().list().execute.return_value = {'items': items + list(extra_items)}
        with patch('holoscope.notifier.requests.post') as post:
            exporter = google_calendar.Exporter(config)
            exporter.create_event(live_events)
            exporter.delete_duplicate_event(live_events)
    return service.events(), [c.kwargs['json']['content'].split('\n')[0] for c in post.call_args_list]


def test_new_event_is_created_and_notified(config):
    api, sent = run(config, [live(collaborate=['猫又おかゆ'], actor='大空スバル')])
    body = api.insert.call_args.kwargs['body']
    assert body['summary'] == '[猫又おかゆ コラボ] Ch: T'
    assert all(isinstance(v, str) for v in body['extendedProperties']['private'].values())
    assert sent == ['【通知】新しい配信が追加されました']


def test_unchanged_event_does_nothing(config):
    e = live()
    api, sent = run(config, [e], registered=[e])
    assert not api.insert.called and not api.update.called and not api.delete.called
    assert sent == []


def test_finished_event_is_not_updated_every_time(config):
    now = arrow.utcnow().floor('second')
    e = live(start=now.shift(hours=-5), actual=now.shift(hours=-5), end=now.shift(hours=-1))
    api, sent = run(config, [e], registered=[e])
    assert not api.update.called and sent == []


def test_end_time_is_corrected_once_without_a_notification(config):
    now = arrow.utcnow().floor('second')
    start, end = now.shift(hours=-5), now.shift(hours=-1)
    begun, finished = live(start=start, actual=start), live(start=start, actual=start, end=end)
    api, sent = run(config, [finished], registered=[begun])
    assert api.update.call_count == 1 and sent == []
    assert arrow.get(api.update.call_args.kwargs['body']['end']['dateTime']) == end

    config.google_calendar.enable_actual_end_time = False
    assert not run(config, [finished], registered=[begun])[0].update.called


def test_start_time_change_and_start_are_notified(config):
    start = arrow.utcnow().floor('second').shift(hours=5)
    api, sent = run(config, [live(start=start.shift(hours=1))], registered=[live(start=start)])
    assert api.update.call_count == 1 and sent == ['【通知】配信開始時刻が変更されました']
    begun = live(start=start, actual=start.shift(minutes=1))
    api, sent = run(config, [begun], registered=[live(start=start)])
    assert api.update.call_count == 1 and sent == ['【通知】配信が開始されました']


def test_soon_start_is_notified(config):
    e = live(start=arrow.utcnow().shift(minutes=10))
    assert run(config, [e], registered=[e])[1] == ['【通知】配信がもうすぐ開始されます！']


def test_duplicate_collab_is_deleted(config):
    start = arrow.utcnow().floor('second').shift(hours=5)
    collab = live('v2', start, collaborate=['猫又おかゆ', '大空スバル'], actor='大神ミオ')
    own = live('v1', start)
    api, _ = run(config, [own], registered=[own, collab])
    assert [c.kwargs['eventId'] for c in api.delete.call_args_list] == ['cal-v2']


def test_manually_added_event_is_ignored(config):
    manual = {'id': 'm', 'summary': '[メモ] 歯医者', 'start': {'date': '2027-01-01'}}
    api, _ = run(config, [live()], extra_items=[manual])
    assert api.insert.call_count == 1 and not api.delete.called


def test_calendar_failure_does_not_create_duplicates(config):
    service = MagicMock()
    service.events().list().execute.side_effect = OSError
    with patch('holoscope.utils.TokenManager'), patch('holoscope.utils.build', return_value=service):
        with pytest.raises(OSError):
            google_calendar.Exporter(config)


def test_message_format(config):
    """LINE で送っていた時と同じ文面であること"""
    e = live(start=arrow.get('2026-12-31T15:00:00Z'), collaborate=['猫又おかゆ'], actor='大空スバル')
    assert utils.create_message(e) == (
        'タイトル: [猫又おかゆ コラボ] Ch: T\n'
        'チャンネル: Ch\n'
        '開始時刻: 2027/01/01 00:00:00\n'
        '配信URL: https://www.youtube.com/watch?v=v1')


def test_only_unfinished_events_are_tracked(config):
    now = arrow.utcnow()
    registered = [live('future', now.shift(days=3)), live('started', now.shift(hours=-3)),
                  live('old', now.shift(hours=-30)),
                  live('ended', now.shift(hours=-3), now.shift(hours=-3), now.shift(hours=-1))]
    service = MagicMock()
    with patch('holoscope.utils.TokenManager'), patch('holoscope.utils.build', return_value=service):
        calendar = GoogleCalendarUtils(config)
        service.events().list().execute.return_value = {
            'items': [{'id': e.id, **calendar._create_event_data(e)} for e in registered]}
        assert google_calendar.Exporter(config).get_tracked_ids() == ['future', 'started']
