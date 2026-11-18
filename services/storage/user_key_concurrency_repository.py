from __future__ import annotations

from datetime import datetime, timezone

from sqlalchemy import Column, DateTime, Integer, String, text
from sqlalchemy.orm import sessionmaker

from services.application_database import (
    DatabaseBase,
    initialize_application_database,
    resolve_database_url,
)


class UserKeyConcurrencyModel(DatabaseBase):
    """User Key 级别的共享并发计数；每条 key 一行，事务内增减。"""

    __tablename__ = "user_key_concurrency"

    key_id = Column(String(64), primary_key=True)
    active = Column(Integer, nullable=False, default=0)
    updated_at = Column(DateTime(timezone=True), nullable=False)


class UserKeyConcurrencyRepository:
    def __init__(self, database_url: str | None = None) -> None:
        self.database_url = database_url or resolve_database_url()
        self.engine = initialize_application_database(self.database_url)
        self.Session = sessionmaker(bind=self.engine, expire_on_commit=False)

    def _lock(self, session: object) -> None:
        if self.engine.dialect.name == "sqlite":
            session.execute(text("BEGIN IMMEDIATE"))
        elif self.engine.dialect.name == "postgresql":
            session.execute(text("SELECT pg_advisory_xact_lock(hashtext(:key))"), {"key": "user_key_concurrency"})

    def acquire(self, key_id: str, limit: int) -> bool:
        """事务内检查并占位；超限返回 False。limit<=0 表示不限，直接成功但不落表。"""
        if limit <= 0:
            return True
        session = self.Session()
        try:
            self._lock(session)
            row = session.get(UserKeyConcurrencyModel, key_id)
            active = int(row.active) if row is not None else 0
            if active >= limit:
                session.rollback()
                return False
            if row is None:
                session.add(UserKeyConcurrencyModel(
                    key_id=key_id,
                    active=1,
                    updated_at=datetime.now(timezone.utc),
                ))
            else:
                row.active = active + 1
                row.updated_at = datetime.now(timezone.utc)
            session.commit()
            return True
        except Exception:
            session.rollback()
            raise
        finally:
            session.close()

    def release(self, key_id: str) -> None:
        """事务内释放一位；不存在则忽略。"""
        session = self.Session()
        try:
            self._lock(session)
            row = session.get(UserKeyConcurrencyModel, key_id)
            if row is None:
                session.rollback()
                return
            remaining = max(0, int(row.active) - 1)
            if remaining == 0:
                session.delete(row)
            else:
                row.active = remaining
                row.updated_at = datetime.now(timezone.utc)
            session.commit()
        except Exception:
            session.rollback()
            raise
        finally:
            session.close()