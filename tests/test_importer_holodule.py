"""holodule importer のユニットテスト。外部通信はしない。"""

from unittest.mock import MagicMock, patch

import arrow
import pytest
import requests

from holoscope.datamodel import YoutubeConfiguration
from holoscope.errors import ConfigrationError, RestError
from holoscope.importer_plugin.holodule import Importer
from holoscope.uploads import find_video_ids

OKAYU = 'UCvaTdHTWBGv3MKj3KVqJVCw'
SUBARU = 'UCvzGlP9oQwU--Y0r9id_jnA'
MIO = 'UCp-5t9SrOQwXMU7iIjQfARg'
HANDLES = {OKAYU: '@nekomataokayu', SUBARU: '@oozorasubaru'}


def video(video_id, channel_id, description='', title='T', start='2027-01-01T12:00:00Z'):
    return {'id': video_id, 'liveStreamingDetails': {'scheduledStartTime': start},
            'snippet': {'channelId': channel_id, 'channelTitle': 'Ch', 'title': title,
                        'description': description}}


def run(config, videos, html=None, uploads=(), error=None, **kwargs):
    config.holodule.holomenbers = ['猫又おかゆ', '大空スバル']
    if html is None:
        html = ''.join(f'<a href="https://www.youtube.com/watch?v={v["id"]}">' for v in videos)
    youtube = MagicMock()
    youtube.channels().list.side_effect = lambda id, part: MagicMock(execute=lambda: {
        'items': [{'id': c, 'snippet': {'customUrl': HANDLES[c]}} for c in id.split(',')]})
    youtube.videos().list.side_effect = lambda id, part: MagicMock(execute=lambda: {
        'items': [v for v in videos if v['id'] in id.split(',')]})
    def get(url, **_):
        if 'playlistItems' in url:
            return MagicMock(ok=True, json=lambda: {
                'items': [{'contentDetails': {'videoId': v}} for v in uploads]})
        if error:
            raise error
        return MagicMock(text=html)

    config.youtube = YoutubeConfiguration(api_key='k')
    with patch('requests.get', side_effect=get) as mock:
        importer = Importer(config, youtube, **kwargs)
    importer.used_fallback = any('playlistItems' in c.args[0] for c in mock.call_args_list)
    return importer


def collaborate(config, **kwargs):
    events = run(config, [video('aaaaaaaaaaa', MIO, **kwargs)]).live_events
    return events[0].collaborate if events else None


def test_video_ids_are_found_regardless_of_html_structure(config):
    html = '''<x href='https://www.youtube.com/watch?v=aaaaaaaaaaa'>"https://youtu.be/bbbbbbbbbbb"
    youtube.com/live/ccccccccccc https://www.twitch.tv/x https://www.youtube.com/watch?v=aaaaaaaaaaa'''
    videos = [video(c * 11, OKAYU, start=f'2027-01-0{n}T00:00:00Z') for n, c in enumerate('abc', 1)]
    importer = run(config, videos, html)
    assert importer.program_count == 3
    assert [e.id for e in importer.live_events] == ['aaaaaaaaaaa', 'bbbbbbbbbbb', 'ccccccccccc']


def test_own_stream_has_no_collaborate(config):
    event = run(config, [video('aaaaaaaaaaa', OKAYU, '@nekomataokayu @OozoraSubaru')]).live_events[0]
    assert event.actor == '猫又おかゆ' and event.collaborate == []


@pytest.mark.parametrize('text', [
    '@OozoraSubaru', 'with @oozorasubaru.', '@OozoraSubaruさん', f'youtube.com/channel/{SUBARU}',
    'https://www.youtube.com/@OozoraSubaru/streams'])
def test_mention_in_description_is_collab(config, text):
    assert collaborate(config, description=text) == ['大空スバル']


def test_mention_in_title_and_multiple_members(config):
    assert collaborate(config, title='w/ @OozoraSubaru', description='@NekomataOkayu') == [
        '猫又おかゆ', '大空スバル']


@pytest.mark.parametrize('text', [
    '', '@oozorasubaru2', '@oozorasubaru_sub', '@oozorasubaru.ch', '大空スバル'])
def test_unrelated_stream_is_ignored(config, text):
    assert collaborate(config, description=text) is None


def test_collab_at_the_same_time_as_own_stream_is_removed(config):
    videos = [video('aaaaaaaaaaa', MIO, '@OozoraSubaru'), video('bbbbbbbbbbb', SUBARU)]
    assert [e.id for e in run(config, videos).live_events] == ['bbbbbbbbbbb']


def test_more_than_50_videos(config):
    videos = [video(f'{n:011}', OKAYU) for n in range(120)]
    assert len(run(config, videos).live_events) == 120


def test_empty_page(config):
    importer = run(config, [], '<html></html>', health=MagicMock(baseline=0, claim_fallback=lambda: False))
    assert importer.program_count == 0 and importer.live_events == [] and importer.problem


def test_no_videos_from_youtube_is_an_error(config):
    with pytest.raises(RestError):
        run(config, [], 'https://www.youtube.com/watch?v=aaaaaaaaaaa')


def test_unknown_member_is_an_error(config):
    config.holodule.holomenbers = ['存在しない']
    with patch('holoscope.importer_plugin.holodule.requests.get', return_value=MagicMock(text='')):
        with pytest.raises(ConfigrationError):
            Importer(config, MagicMock())


def upcoming(video_id, state='upcoming', **shift):
    v = video(video_id, OKAYU, start=arrow.utcnow().shift(**shift).isoformat())
    v['snippet']['liveBroadcastContent'] = state
    return v


def test_registered_stream_is_tracked_without_holodule(config):
    known = video('aaaaaaaaaaa', OKAYU)
    importer = run(config, [known], error=requests.ConnectionError(), known_ids=['aaaaaaaaaaa'],
                   health=MagicMock(baseline=167, claim_fallback=lambda: False))
    assert [e.id for e in importer.live_events] == ['aaaaaaaaaaa']
    assert 'ConnectionError' in importer.problem and not importer.used_fallback


def test_fallback_is_not_used_while_holodule_works(config):
    importer = run(config, [video('aaaaaaaaaaa', OKAYU)], uploads=['bbbbbbbbbbb'])
    assert importer.problem is None and not importer.used_fallback


@pytest.mark.parametrize('kwargs', [
    {'error': requests.ConnectionError()},
    {'html': ''},
    {'html': 'youtu.be/zzzzzzzzzzz', 'health': MagicMock(baseline=167)},
    {'force_fallback': True}])
def test_fallback_finds_only_current_streams(config, kwargs):
    videos = [
        upcoming('soon0000000', hours=5),
        upcoming('live0000000', state='live', hours=-30),
        upcoming('notice00000', days=300),
        upcoming('abandoned00', days=-10),
        upcoming('finished000', state='none', hours=-3)]
    importer = run(config, videos, **{'html': '', 'uploads': [v['id'] for v in videos], **kwargs})
    assert sorted(e.id for e in importer.live_events) == ['live0000000', 'soon0000000']


def test_uploads_failure():
    ng, gone = MagicMock(ok=False, status_code=403), MagicMock(ok=False, status_code=404)
    ok = MagicMock(ok=True, json=lambda: {'items': [{'contentDetails': {'videoId': 'a'}}]})
    with patch('requests.get', side_effect=[gone, ok]):
        assert find_video_ids(['UC1', 'UC2'], 'k') == ['a']
    with patch('requests.get', return_value=ng), pytest.raises(RestError):
        find_video_ids(['UC1', 'UC2'], 'k')
