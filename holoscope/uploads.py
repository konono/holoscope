#!/usr/bin/env python
# -*- coding: utf-8 -*-

"""ホロジュールが使えない時の代替として、各チャンネルのアップロード一覧から配信を探す"""

import logging
from concurrent.futures import ThreadPoolExecutor

import arrow
import requests

from .errors import RestError

log = logging.getLogger(__name__)

PLAYLIST_ITEMS_URL = 'https://www.googleapis.com/youtube/v3/playlistItems'
ITEMS_PER_CHANNEL = 20
# ホロジュールの掲載範囲に合わせる。お知らせ用の遠い未来の枠や、放置された過去の枠を除く
PAST_HOURS = 24
FUTURE_DAYS = 3


def find_video_ids(channel_ids, api_key) -> list:
    def fetch(channel_id):
        try:
            response = requests.get(
                PLAYLIST_ITEMS_URL,
                # チャンネルID UCxxx のアップロード一覧は UUxxx
                params={'part': 'contentDetails', 'playlistId': 'UU' + channel_id[2:],
                        'maxResults': ITEMS_PER_CHANNEL},
                # URL に含めると例外メッセージ等に漏れるため、ヘッダで渡す
                headers={'X-Goog-Api-Key': api_key},
                timeout=(3.0, 7.5))
        except requests.RequestException as e:
            return type(e).__name__, []
        if not response.ok:
            return response.status_code, []
        return None, [item['contentDetails']['videoId'] for item in response.json().get('items', [])]

    channel_ids = list(channel_ids)
    with ThreadPoolExecutor(10) as executor:
        results = list(executor.map(fetch, channel_ids))
    # 404 は活動を終えたチャンネルで起こるため、異常とはみなさない
    failed = [error for error, _ in results if error not in (None, 404)]
    if len(failed) > len(channel_ids) / 2:
        raise RestError(f'Failed to fetch uploads of {len(failed)} channels: {set(failed)}')
    if failed:
        log.warning(f'Failed to fetch uploads of {len(failed)} channels: {set(failed)}')
    video_ids = list(dict.fromkeys(video_id for _, ids in results for video_id in ids))
    if not video_ids:
        raise RestError('No videos were found in the uploads playlists')
    log.info(f'{len(video_ids)} videos found in the uploads playlists.')
    return video_ids


def is_current(video) -> bool:
    """配信中か、もうすぐ始まる配信か"""
    state = video['snippet'].get('liveBroadcastContent')
    if state == 'live':
        return True
    scheduled = video.get('liveStreamingDetails', {}).get('scheduledStartTime')
    if state != 'upcoming' or not scheduled:
        return False
    now = arrow.utcnow()
    return now.shift(hours=-PAST_HOURS) <= arrow.get(scheduled) <= now.shift(days=FUTURE_DAYS)
