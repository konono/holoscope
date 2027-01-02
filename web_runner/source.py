"""ホロジュールと YouTube から取得した結果を、全員で再利用する"""

import threading
import time
from datetime import datetime
from zoneinfo import ZoneInfo

import requests

from holoscope.datamodel import (
    Configuration,
    GoogleCalendarConfiguration,
    HoloduleConfiguration,
    LiveEvent,
    YoutubeConfiguration,
)
from holoscope.importer_plugin.holodule import Importer
from holoscope.members import FavoriteMembers, load_members
from holoscope.utils import YoutubeUtils

CHUNK = 50  # YouTube API が1回で受け付ける件数
# 手動の同期では、この秒数以内に取得した結果があれば再取得しない
REUSE_SECONDS = 5 * 60
# 1日の消費がこれを超えたら、手動の同期では取得しない。標準の枠 (10,000) の残りは自動の同期に使う
MANUAL_LIMIT = 5000
# 取得を止めている時に、代わりに使ってよい結果の古さ
STALE_SECONDS = 60 * 60
# 記録した時刻を1回の同期で再取得する上限 (1つで CHUNK 件)
REFRESH_CHUNKS = 10
VIDEO_KEYS = ('title', 'description', 'channelId', 'channelTitle', 'liveBroadcastContent')


def viewer_count(video):
    """配信中なら、視聴中の人数を返す。分からなければ None を返す"""
    times = video.get('liveStreamingDetails', {})
    if 'actualStartTime' not in times or 'actualEndTime' in times or times.get('concurrentViewers') is None:
        return None
    return int(times['concurrentViewers'])


def exact_times(videos):
    """始まった配信の、動画の ID、開始の時刻、終了の時刻を返す。終わっていなければ、終了の時刻は0"""
    for event in (LiveEvent(video, None, []) for video in videos if video):
        if event.actual_start_time:
            ended = event.actual_end_time
            yield event.id, int(event.actual_start_time.timestamp()), int(ended.timestamp()) if ended else 0


class LimitReached(Exception):
    """利用枠を守るために取得を止めていて、代わりに使える結果もない"""


class Quota:
    """YouTube API の1日の消費量を数える。枠は太平洋時間の0時に戻る"""

    def __init__(self, store):
        self.store = store

    @staticmethod
    def _today():
        return datetime.now(ZoneInfo('America/Los_Angeles')).date().isoformat()

    @property
    def used(self):
        state = self.store.state('quota')
        return state['units'] if state.get('day') == self._today() else 0

    def spend(self, units):
        self.store.spend(self._today(), units)


class SharedYoutube(YoutubeUtils):
    """一度取得した動画とチャンネルは、もう一度取得しない"""

    def __init__(self, youtube_instance, quota):
        super().__init__(youtube_instance)
        self.quota = quota
        self.videos = {}
        self.channels = {}
        self.frozen = False
        self.changed = False
        self._error = None

    def get_live_events(self, video_ids):
        return self._cached(self.videos, video_ids, super().get_live_events, self._slim)

    def get_channels(self, channel_ids):
        def slim(channel):
            return {'id': channel['id'], 'snippet': {'customUrl': channel['snippet'].get('customUrl')},
                    'subscribers': channel.get('statistics', {}).get('subscriberCount')}
        return self._cached(self.channels, channel_ids, super().get_channels, slim)

    @staticmethod
    def _slim(video):
        """保存する量を減らすため、使う項目だけを残す"""
        snippet = {k: v for k, v in video['snippet'].items() if k in VIDEO_KEYS}
        slim = {'id': video['id'], 'snippet': snippet}
        if 'liveStreamingDetails' in video:
            slim['liveStreamingDetails'] = video['liveStreamingDetails']
        return slim

    def fetch_videos(self, video_ids):
        """前に取得した結果を使わずに再取得する。1回に CHUNK 件まで"""
        self.quota.spend(1)
        return super().get_live_events(video_ids)

    def _cached(self, cache, ids, fetch, slim):
        ids = list(dict.fromkeys(ids))
        missing = [] if self.frozen else [i for i in ids if i not in cache]
        for start in range(0, len(missing), CHUNK):
            if self._error:
                # 枠切れなどの時に、人数分の失敗を繰り返さない
                raise self._error
            chunk = missing[start:start + CHUNK]
            self.quota.spend(1)
            try:
                found = {item['id']: slim(item) for item in fetch(chunk)}
            except Exception as e:
                self._error = e
                raise
            # 削除された動画なども、存在しないことを覚えておく
            cache.update({i: found.get(i) for i in chunk})
            self.changed = True
        return [cache[i] for i in ids if cache.get(i)]


class Source:
    def __init__(self, youtube_instance, health, store, fresh=True):
        self.store = store
        self.quota = Quota(store)
        self.youtube = SharedYoutube(youtube_instance, self.quota)
        self.health = health
        self.fetched_at = time.time()
        # ホロジュールと代替取得の結果。取得に失敗したら None
        self.lists = {}
        self.restored = False
        self._prefetched = False
        self._available = None
        self._results = {}
        # 取得は1つのスレッドだけが行い、ほかは結果を待つ
        self.lock = threading.RLock()
        if not fresh:
            self._restore()

    def _restore(self):
        frozen = self.quota.used >= MANUAL_LIMIT
        saved = self.store.state('snapshot')
        age = time.time() - saved.get('fetched_at', 0)
        if age < (STALE_SECONDS if frozen else REUSE_SECONDS):
            self.fetched_at = saved['fetched_at']
            self.lists = saved['lists']
            self.youtube.videos, self.youtube.channels = saved['videos'], saved['channels']
            self.restored = True
            self.health.reuse('fallback' in self.lists)
        elif frozen:
            raise LimitReached
        self.youtube.frozen = frozen

    def save(self):
        """次の手動の同期で使えるように保存する。取得した時刻は、最初に取得した時のまま変えない"""
        if self.youtube.changed and 'holodule' in self.lists:
            self.store.save_state('snapshot', {
                'fetched_at': self.fetched_at, 'lists': self.lists,
                'videos': self.youtube.videos, 'channels': self.youtube.channels})
            self.store.save_state('catalog', {
                'fetched_at': int(self.fetched_at), 'streams': self._catalog()})
            self._save_numbers()
            self.store.save_times(int(self.fetched_at), exact_times(self.youtube.videos.values()))

    def refresh_times(self, stats_days):
        """記録した時刻を、保存できる期限が来る前に再取得する。YouTube からなくなったものは、時刻を消す"""
        now = int(time.time())
        ids = self.store.old_times(now - stats_days * 86400 * 2 // 3, REFRESH_CHUNKS * CHUNK)
        for start in range(0, len(ids), CHUNK):
            chunk = ids[start:start + CHUNK]
            times = list(exact_times(self.youtube.fetch_videos(chunk)))
            self.store.save_times(now, times, set(chunk) - {row[0] for row in times})

    def _save_numbers(self):
        """視聴中の人数と登録者数を記録する。どちらも、公開していないチャンネルでは取得できない"""
        videos = filter(None, self.youtube.videos.values())
        channels = filter(None, self.youtube.channels.values())
        self.store.save_numbers(
            int(self.fetched_at),
            [(video['id'], video['snippet']['channelId'], viewers)
             for video in videos if (viewers := viewer_count(video)) is not None],
            [(channel['id'], int(channel['subscribers']))
             for channel in channels if channel.get('subscribers')])

    def _catalog(self):
        """推しを変えた時に、画面が同期を待たずに選び直せるよう、全員分の配信を返す

        終わった配信も、同じ時刻のコラボを除く判定に使うので残す
        """
        members = load_members()
        everyone = FavoriteMembers(sorted(self.available_names(members)), self.youtube)
        ids = dict.fromkeys(i for found in self.lists.values() for i in found or ())
        catalog = []
        for video in filter(None, map(self.youtube.videos.get, ids)):
            if 'scheduledStartTime' not in video.get('liveStreamingDetails', {}):
                continue
            event = LiveEvent(video, None, [])
            mentions = [members[name] for name in everyone.find_mentioned(video['snippet'])]
            if mentions or everyone.find_owner(video['snippet']):
                catalog.append({
                    'id': event.id, 'title': event.title,
                    'start': int(event.scheduled_start_time.timestamp()),
                    'live': bool(event.actual_start_time and not event.actual_end_time),
                    'ended': bool(event.actual_end_time),
                    'started': int(event.actual_start_time.timestamp()) if event.actual_start_time else 0,
                    'host': event.channel_id,
                    'channel': event.channel_title, 'mentions': mentions,
                    'viewers': viewer_count(video)})
        return catalog

    def available_names(self, members):
        """今も YouTube にチャンネルがあるメンバーの名前を返す"""
        with self.lock:
            if self._available is None:
                channels = self.youtube.get_channels(list(members.values()))
                alive = {c['id'] for c in channels if c['snippet'].get('customUrl')}
                self._available = {name for name, channel_id in members.items() if channel_id in alive}
            return self._available

    def events(self, config, known_ids):
        """推しの配信を選ぶ。推しと追跡中の配信が同じ人には、同じ結果を再利用する"""
        listed = self.lists.get('holodule') or ()
        key = (tuple(config.holodule.holomenbers), tuple(i for i in known_ids if i not in listed))
        if key not in self._results:
            importer = SharedImporter(config, self, known_ids)
            self._results[key] = importer.live_events, importer.problem
        return self._results[key]

    def collect(self, api_key):
        """利用者の同期で取得していなければ、全員を推しに選んだ時と同じものを取得する"""
        if 'holodule' not in self.lists:
            self.events(Configuration(
                holodule=HoloduleConfiguration(holomenbers=sorted(self.available_names(load_members()))),
                google_calendar=GoogleCalendarConfiguration(calendar_id=''),
                youtube=YoutubeConfiguration(api_key=api_key)), ())

    def dropped(self, video_ids):
        """ホロジュールの一覧から消えたが、動画は今もあるものを返す"""
        listed = self.lists.get('holodule') or ()
        missing = [i for i in video_ids if i not in listed]
        self.videos(missing)
        # 取得を止めている間は、動画があるかどうか分からないものも残す
        return {i for i in missing if self.youtube.videos.get(i, True)}

    def gone(self, video_ids):
        """YouTube からなくなったものを返す。取得を止めていて分からないものは含めない"""
        self.videos(video_ids)
        return {i for i in video_ids if self.youtube.videos.get(i, True) is None}

    def videos(self, video_ids):
        with self.lock:
            return self._videos(video_ids)

    def _videos(self, video_ids):
        if not self._prefetched:
            # 1人ずつ取得すると人数分の消費になるため、全員が追跡中の配信を先にまとめて取得する
            self._prefetched = True
            self.youtube.get_live_events([*video_ids, *self.store.tracked_video_ids()])
        return self.youtube.get_live_events(video_ids)


class SharedImporter(Importer):
    """Lambda 版と同じ選び方のまま、取得だけを Source に任せる"""

    def __init__(self, config, source, known_ids=()):
        self.source = source
        super().__init__(config, None, known_ids, health=source.health)

    def _get_live_events(self):
        self.youtube_utils = self.source.youtube
        return super()._get_live_events()

    def _get_videos(self, video_ids):
        return self.source.videos(video_ids)

    def _get_video_ids(self):
        lists = self.source.lists
        with self.source.lock:
            if 'holodule' not in lists:
                try:
                    lists['holodule'] = super()._get_video_ids()
                except requests.RequestException:
                    lists['holodule'] = None
        if lists['holodule'] is None:
            raise requests.ConnectionError
        return lists['holodule']

    def _get_fallback_videos(self, exclude):
        with self.source.lock:
            return self._find_fallback_videos(exclude)

    def _find_fallback_videos(self, exclude):
        lists = self.source.lists
        if 'fallback' not in lists:
            lists['fallback'] = None
            # アップロード一覧は、1チャンネルにつき1回の取得が必要
            self.source.quota.spend(len(self.source.youtube.channels))
            lists['fallback'] = [v['id'] for v in super()._get_fallback_videos(set())]
        if lists['fallback'] is None:
            raise requests.ConnectionError
        return self.source.videos([i for i in lists['fallback'] if i not in exclude])
