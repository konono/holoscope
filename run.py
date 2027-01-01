#!/usr/bin/env python
# -*- coding: utf-8 -*-

import argparse
import logging
from logging import FileHandler
from logging import Formatter
from logging import NOTSET
from logging import StreamHandler

import os
import sys

from holoscope.config import ConfigLoader
from holoscope.core import Holoscope

FORMAT = "[%(asctime)s] [%(levelname)s][%(module)s][%(funcName)s]: %(message)s"

log = logging.getLogger(__name__)


def lambda_handler(event, context):
    cl = ConfigLoader()
    config = cl.config
    logging.basicConfig(
        level=(config.general.loglevel).upper(),
        format="[{asctime}] [{levelname}][{module}][{funcName}]: {message}",
        style='{',
        stream=sys.stdout,
        force=True
    )
    holoscope = Holoscope(config)
    holoscope.run()


def set_stream_handler(loglevel):
    stream_handler = StreamHandler()
    stream_handler.setLevel(loglevel)
    stream_handler.setFormatter(
        Formatter(FORMAT)
    )
    return stream_handler


def set_file_handler(logdir, logfile, loglevel):
    if not os.path.isdir(logdir):
        os.makedirs(logdir, exist_ok=True)
    file_handler = FileHandler(f"{logdir}/{logfile}")
    file_handler.setLevel(loglevel)
    file_handler.setFormatter(
        Formatter(FORMAT)
    )
    return file_handler


if __name__ == '__main__':
    parser = argparse.ArgumentParser()
    parser.add_argument('--dry-run', action='store_true',
                        help='取得した予定を表示するだけで、どこにも書き込まない')
    parser.add_argument('--fallback', action='store_true',
                        help='ホロジュールを使わず、代替のアップロード一覧から取得する (--dry-run 専用)')
    args = parser.parse_args()
    if args.fallback and not args.dry_run:
        parser.error('--fallback は --dry-run と一緒に指定してください')
    cl = ConfigLoader()
    cnf = cl.config
    cnf.general.dry_run = args.dry_run
    stream_handler = set_stream_handler(cnf.general.loglevel)
    file_handler = set_file_handler(cnf.general.logdir,
                                    cnf.general.logfile,
                                    cnf.general.loglevel)
    logging.basicConfig(level=NOTSET, handlers=[stream_handler, file_handler])

    holoscope = Holoscope(cnf, force_fallback=args.fallback)
    holoscope.run()
