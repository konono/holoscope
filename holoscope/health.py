#!/usr/bin/env python
# -*- coding: utf-8 -*-

import logging
import time

import boto3

log = logging.getLogger(__name__)

# 前回正常時の件数に対し、この割合を下回ったら異常とみなす
DROP_RATIO = 0.3
# 代替取得は API を多く消費するため、1時間に1回までにする (定期実行のずれを見込んで55分)
FALLBACK_INTERVAL = 55 * 60


def find_problem(count, baseline=0):
    """ホロジュールの取得件数が異常なら、その説明を返す"""
    if count == 0:
        return 'ホロジュールから配信を1件も取得できませんでした。'
    if count < baseline * DROP_RATIO:
        return f'ホロジュールの取得件数が激減しました ({baseline}件 → {count}件)。'
    return None


class HealthMonitor(object):
    """取得結果の異常を検知し、状態が変わった時だけ通知する"""

    def __init__(self, config, notifier):
        self.notifier = notifier
        self.hash_key_name = config.aws.dynamodb_hash_key_name
        # 同じテーブルを複数の設定で共有しても状態が混ざらないようにする
        self.hash_key = f'health:{config.google_calendar.calendar_id}'
        self._state = None
        self.table = None
        if config.aws.access_key_id and config.aws.secret_access_key:
            self.table = boto3.resource(
                'dynamodb',
                aws_access_key_id=config.aws.access_key_id,
                aws_secret_access_key=config.aws.secret_access_key).Table(config.aws.dynamodb_table)

    @property
    def state(self) -> dict:
        if self._state is None:
            response = self.table.get_item(Key={self.hash_key_name: self.hash_key}) if self.table else {}
            self._state = response.get('Item', {})
        return self._state

    def _update(self, **values):
        if self.table:
            self.table.update_item(
                Key={self.hash_key_name: self.hash_key},
                UpdateExpression='set ' + ', '.join(f'{key}=:{key}' for key in values),
                ExpressionAttributeValues={f':{key}': value for key, value in values.items()})
        self.state.update(values)

    @property
    def baseline(self) -> int:
        return int(self.state.get('program_count', 0))

    def claim_fallback(self) -> bool:
        """代替取得を今回実行してよければ、実行時刻を記録して True を返す"""
        now = int(time.time())
        if now - int(self.state.get('fallback_at', 0)) < FALLBACK_INTERVAL:
            return False
        self._update(fallback_at=now)
        return True

    def report(self, problem, count):
        was_healthy = self.state.get('healthy', True)
        if problem:
            log.error(problem)
            # 送信できた時だけ記録し、失敗時は次回に再送する
            if was_healthy and self.notifier.send(f'⚠️ 【異常】{problem}'):
                self._update(healthy=False)
            return
        if not was_healthy:
            self.notifier.send(f'✅ 【復旧】ホロジュールの取得が正常に戻りました ({count}件)。')
        if not was_healthy or self.baseline != count:
            self._update(healthy=True, program_count=count)

    def report_error(self, error):
        # 例外メッセージは API キーを含みうるため、型名だけを通知する
        self.report(f'処理中にエラーが発生しました ({type(error).__name__})。', 0)
