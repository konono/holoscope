"""統計に使うため、ホロジュールに載った全員分の配信を記録する

YouTube API で取得した情報は30日を超えて保存できないため、ここには混ぜない
"""

import re
import time

import arrow
import requests

URL = 'https://schedule.hololive.tv/api/list'
VIDEO_ID = re.compile(r'(?:[?&]v=|/live/|youtu\.be/)([\w-]{11})(?![\w-])')
STATES = (1, 2, 3)  # 終了か動画、配信中、予定


def parse(body):
    """(動画 ID, 配信者, タイトル, コラボ相手, 開始時刻, 状態) の一覧を返す"""
    found = {}
    for group in body['dateGroupList']:
        for video in group['videoList']:
            video_id = VIDEO_ID.search(video['url'])
            if not video_id or video['status'] not in STATES:
                continue
            start = arrow.get(video['datetime'], 'YYYY/MM/DD HH:mm:ss', tzinfo='Asia/Tokyo')
            found[video_id[1]] = (video_id[1], video['name'], video['title'].strip(),
                                  [talent['name'] for talent in video['collaboTalents']],
                                  int(start.timestamp()), video['status'])
    return list(found.values())


def record(store):
    """今の一覧を記録し、件数を返す"""
    seen_at = int(time.time())
    response = requests.get(URL, timeout=(3.0, 7.5))
    response.raise_for_status()
    videos = parse(response.json())
    store.save_history(videos, seen_at)
    return len(videos)
