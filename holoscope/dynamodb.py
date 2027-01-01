#!/usr/bin/env python
# -*- coding: utf-8 -*-

import boto3


def get_table(config):
    """
    設定されていれば DynamoDB のテーブルを返す

    認証情報は設定ファイルに書かず、boto3 の標準の方法で取得する。
    Lambda では実行ロール、手元では AWS_PROFILE が使われる
    """
    if not config.aws or not config.aws.dynamodb_table:
        return None
    return boto3.resource('dynamodb').Table(config.aws.dynamodb_table)
