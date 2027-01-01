#!/usr/bin/env python
# -*- coding: utf-8 -*-

import logging
import re
import requests

from .. import uploads
from ..datamodel import LiveEvent
from ..errors import RestError
from ..health import find_problem
from ..members import FavoriteMembers, load_members
from ..utils import YoutubeUtils

log = logging.getLogger(__name__)

# HTMLの構造は変わりやすいため解析せず、動画IDだけを取り出す
VIDEO_ID_PATTERN = re.compile(r'(?:youtube\.com/(?:watch\?v=|live/)|youtu\.be/)([\w-]{11})')


class Importer(object):
    """ホロジュールから配信を探し、推しの配信と推しが出演するコラボを返す"""

    def __init__(self, config, youtube_instance, known_ids=(), health=None, force_fallback=False):
        """
        known_ids: 登録済みの配信。ホロジュールに載っていなくても最新の状態を取得する
        health: 前回の件数との比較と、代替取得の頻度制限に使う
        force_fallback: ホロジュールを使わず、代替取得だけを行う (動作確認用)
        """
        self.cnf = config
        self.known_ids = list(known_ids)
        self.health = health
        self.force_fallback = force_fallback
        self.problem = None
        self.program_count = 0
        self.youtube_utils = YoutubeUtils(youtube_instance)
        self.live_events = self._get_live_events()

    def _get_live_events(self) -> list:
        video_ids = [] if self.force_fallback else self._get_holodule_ids()
        video_ids = list(dict.fromkeys(video_ids + self.known_ids))
        favorites = FavoriteMembers(self.cnf.holodule.holomenbers, self.youtube_utils)
        videos = self._get_videos(video_ids)
        if self.program_count and not self.problem and not videos:
            raise RestError('YouTube API returned no videos')
        if self.force_fallback or (self.problem and (not self.health or self.health.claim_fallback())):
            videos += self._get_fallback_videos(set(video_ids))
        return self._deduplicate_live_events(self._select_events(videos, favorites))

    def _get_holodule_ids(self) -> list:
        try:
            video_ids = self._get_video_ids()
        except requests.RequestException as e:
            self.problem = f'ホロジュールに接続できませんでした ({type(e).__name__})。'
            return []
        self.program_count = len(video_ids)
        self.problem = find_problem(self.program_count, self.health.baseline if self.health else 0)
        return video_ids

    def _get_fallback_videos(self, exclude) -> list:
        log.warning('Searching the uploads playlists instead of holodule.')
        video_ids = uploads.find_video_ids(set(load_members().values()), self.cnf.youtube.api_key)
        videos = self._get_videos([video_id for video_id in video_ids if video_id not in exclude])
        return [video for video in videos if uploads.is_current(video)]

    def _get_video_ids(self) -> list:
        r = requests.get(self.cnf.holodule.holodule_url, timeout=(3.0, 7.5))
        r.raise_for_status()
        return list(dict.fromkeys(VIDEO_ID_PATTERN.findall(r.text)))

    def _get_videos(self, video_ids) -> list:
        videos = []
        # YouTube APIは50件までなのでチャンク分割
        for start in range(0, len(video_ids), 50):
            videos += self.youtube_utils.get_live_events(video_ids[start:start + 50])
        return videos

    def _select_events(self, videos, favorites) -> list:
        events = []
        for video in videos:
            if 'scheduledStartTime' not in video.get('liveStreamingDetails', {}):
                continue
            snippet = video['snippet']
            owner = favorites.find_owner(snippet)
            collaborate = [] if owner else favorites.find_mentioned(snippet)
            if not owner and not collaborate:
                continue
            event = LiveEvent(video, owner or snippet['channelTitle'], collaborate)
            events.append(event)
            log.info(f'Live event found [{event.id}] {event.channel_title}:{event.title}.')
        return events

    def _deduplicate_live_events(self, events) -> list:
        """推しの主配信とコラボ配信の時間が重複している場合、コラボ側を除外する"""
        favorites = set(self.cnf.holodule.holomenbers)

        # 主配信（コラボなし）を (actor, scheduled_start_time) でインデックス化
        primary_keys = set()
        for e in events:
            if not e.collaborate:
                primary_keys.add((e.actor, e.scheduled_start_time))

        seen_ids = set()
        result = []
        for e in events:
            # コラボイベントが主配信と重複する場合は除外
            if e.collaborate:
                is_duplicate = any(
                    (member, e.scheduled_start_time) in primary_keys
                    for member in e.collaborate if member in favorites
                )
                if is_duplicate:
                    log.info(f'{e.title} was deleted because duplicate event.')
                    continue

            # 同一video IDの重複を排除
            if e.id in seen_ids:
                continue
            seen_ids.add(e.id)
            result.append(e)

        return result
