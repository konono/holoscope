"""ホロジュールと YouTube から取得した結果を、1回の実行の中で全員が使い回す"""

from holoscope.importer_plugin.holodule import Importer
from holoscope.utils import YoutubeUtils

CHUNK = 50  # YouTube API が1回で受け付ける件数


class SharedYoutube(YoutubeUtils):
    """一度取得した動画とチャンネルは、もう一度取得しない"""

    def __init__(self, youtube_instance):
        super().__init__(youtube_instance)
        self._videos = {}
        self._channels = {}

    def get_live_events(self, video_ids):
        return self._cached(self._videos, video_ids, super().get_live_events)

    def get_channels(self, channel_ids):
        return self._cached(self._channels, channel_ids, super().get_channels)

    @staticmethod
    def _cached(cache, ids, fetch):
        missing = [i for i in dict.fromkeys(ids) if i not in cache]
        for start in range(0, len(missing), CHUNK):
            chunk = missing[start:start + CHUNK]
            found = {item['id']: item for item in fetch(chunk)}
            # 削除された動画なども、存在しないことを覚えておく
            cache.update({i: found.get(i) for i in chunk})
        return [cache[i] for i in dict.fromkeys(ids) if cache[i]]


class Source:
    def __init__(self, youtube_instance, health):
        self.youtube = SharedYoutube(youtube_instance)
        self.health = health
        self.memo = {}

    def once(self, key, fetch):
        """最初の1回だけ取得する。失敗も全員に同じ結果を返す"""
        if key not in self.memo:
            try:
                self.memo[key] = (fetch(), None)
            except Exception as e:
                self.memo[key] = (None, e)
        value, error = self.memo[key]
        if error:
            raise error
        return value

    def available_names(self, members):
        """今も YouTube にチャンネルがあるメンバーの名前を返す"""
        channels = self.youtube.get_channels(list(members.values()))
        alive = {c['id'] for c in channels if c['snippet'].get('customUrl')}
        return {name for name, channel_id in members.items() if channel_id in alive}


class SharedImporter(Importer):
    """Lambda 版と同じ選び方のまま、取得だけを Source に任せる"""

    def __init__(self, config, source, known_ids=()):
        self.source = source
        super().__init__(config, None, known_ids, health=source.health)

    def _get_live_events(self):
        self.youtube_utils = self.source.youtube
        return super()._get_live_events()

    def _get_video_ids(self):
        return self.source.once('holodule', super()._get_video_ids)

    def _get_fallback_videos(self, exclude):
        fetch = super()._get_fallback_videos
        videos = self.source.once('fallback', lambda: fetch(set()))
        return [v for v in videos if v['id'] not in exclude]
