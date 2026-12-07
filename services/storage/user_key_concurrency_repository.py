from __future__ import annotations

from contextlib import contextmanager
from datetime import datetime, timezone
from uuid import uuid4

from sqlalchemy import Column, DateTime, Integer, String, text
from sqlalchemy.orm import sessionmaker

from services.application_database import (
    DatabaseBase,
    initialize_application_database,
    resolve_database_url,
)
from services.storage.coordination_repository import ApplicationCoordinationLeaseModel as Lease


class InstanceLeaseLostError(RuntimeError):
    """数据库已确认实例租约丢失，旧实例必须立即停止接单。"""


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

    def active_counts(self, key_ids: list[str]) -> dict[str, int]:
        """按主键批量读取当前页的并发占用，不加写锁或创建计数行。"""
        if not key_ids:
            return {}
        with self.Session() as session:
            rows = session.query(
                UserKeyConcurrencyModel.key_id, UserKeyConcurrencyModel.active,
            ).filter(UserKeyConcurrencyModel.key_id.in_(key_ids)).all()
            return {key_id: int(active) for key_id, active in rows}

    def _lock(self, session: object) -> None:
        if self.engine.dialect.name == "sqlite":
            session.execute(text("BEGIN IMMEDIATE"))
        elif self.engine.dialect.name == "postgresql":
            session.execute(text("SELECT pg_advisory_xact_lock(hashtext(:key))"), {"key": "user_key_concurrency"})

    @contextmanager
    def _transaction(self):
        session = self.Session()
        try:
            self._lock(session)
            yield session
            session.commit()
        except Exception:
            session.rollback()
            raise
        finally:
            session.close()

    def _now(self, session) -> float:
        # 使用数据库时钟，避免多主机时钟偏差导致提前回收。
        sql = ("SELECT CAST(strftime('%s', 'now') AS REAL)"
               if self.engine.dialect.name == "sqlite"
               else "SELECT EXTRACT(EPOCH FROM clock_timestamp())")
        return float(session.execute(text(sql)).scalar_one())

    def register_instance(self, owner: str, seconds: float) -> None:
        with self._transaction() as session:
            session.add(Lease(
                name=f"user-key-instance:{owner}", owner_token=owner,
                expires_at=self._now(session) + seconds,
                updated_at=datetime.now(timezone.utc),
            ))

    def heartbeat(self, owner: str, seconds: float) -> None:
        with self._transaction() as session:
            row = session.get(Lease, f"user-key-instance:{owner}")
            now = self._now(session)
            if row is None or row.expires_at <= now:
                raise InstanceLeaseLostError("实例租约已失效，请重启服务，禁止恢复旧租约")
            row.expires_at = now + seconds
            row.updated_at = datetime.now(timezone.utc)

    def retire_instance(self, owner: str) -> None:
        with self._transaction() as session:
            row = session.get(Lease, f"user-key-instance:{owner}")
            if row is not None:
                row.expires_at = 0

    def live_instances(self) -> set[str]:
        with self.Session() as session:
            return {owner for (owner,) in session.query(Lease.owner_token).filter(
                Lease.name.startswith("user-key-instance:"),
                Lease.expires_at > self._now(session),
            ).all()}

    def claim_recovery(self, owner: str, seconds: float) -> bool:
        with self._transaction() as session:
            now = self._now(session)
            instance = session.get(Lease, f"user-key-instance:{owner}")
            if instance is None or instance.expires_at <= now:
                return False
            row = session.get(Lease, "user-key-recovery-sweep")
            if row is not None and row.expires_at > now:
                return False
            if row is None:
                row = Lease(name="user-key-recovery-sweep")
                session.add(row)
            row.owner_token = owner
            row.expires_at = now + seconds
            row.updated_at = datetime.now(timezone.utc)
            return True

    def acquire(self, key_id: str, limit: int, owner: str) -> str | None:
        """占位与请求归属同事务保存；返回唯一令牌，超限返回 None。"""
        if limit <= 0:
            return ""
        token = f"user-key-slot:{key_id}:{uuid4().hex}"
        if len(token) > 128:
            raise ValueError("用户密钥标识过长")
        with self._transaction() as session:
            instance = session.get(Lease, f"user-key-instance:{owner}")
            if instance is None or instance.expires_at <= self._now(session):
                raise InstanceLeaseLostError("实例租约已失效，不能接收新请求")
            row = session.get(UserKeyConcurrencyModel, key_id)
            active = int(row.active) if row is not None else 0
            if active >= limit:
                return None
            if row is None:
                row = UserKeyConcurrencyModel(key_id=key_id)
                session.add(row)
            row.active = active + 1
            row.updated_at = datetime.now(timezone.utc)
            session.add(Lease(
                name=token, owner_token=owner, expires_at=0,
                updated_at=row.updated_at,
            ))
        return token

    @staticmethod
    def _release_slot(session, slot) -> None:
        key_id = slot.name[len("user-key-slot:"):-33]
        row = session.get(UserKeyConcurrencyModel, key_id)
        if row is not None:
            row.active = max(0, int(row.active) - 1)
            if row.active == 0:
                session.delete(row)
            else:
                row.updated_at = datetime.now(timezone.utc)
        session.delete(slot)

    def release(self, token: str) -> None:
        """只释放该请求自己的占位，重复释放不会扣除其他请求。"""
        if not token.startswith("user-key-slot:"):
            raise ValueError("并发占位令牌无效")
        with self._transaction() as session:
            slot = session.get(Lease, token)
            if slot is not None:
                self._release_slot(session, slot)

    def recover_finished_slots(
        self, owner: str, active_tokens: set[str], *, after: str = "", limit: int = 128,
    ) -> tuple[str, int]:
        """仅回收本实例已结束的请求，分页扫描不触碰其他实例或旧版无归属计数。"""
        if not owner or limit <= 0:
            raise ValueError("并发恢复参数无效")
        count = 0
        with self._transaction() as session:
            slots = session.query(Lease).filter(
                Lease.name.startswith("user-key-slot:"),
                Lease.owner_token == owner,
                Lease.name > after,
            ).order_by(Lease.name).limit(limit + 1).all()
            batch = slots[:limit]
            for slot in batch:
                if slot.name not in active_tokens:
                    self._release_slot(session, slot)
                    count += 1
            cursor = batch[-1].name if len(slots) > limit else ""
        return cursor, count

    def recover_expired_slots(self, limit: int = 128) -> int:
        """分批释放过期实例的请求槽；没有归属的旧计数保持原样。"""
        count = 0
        with self._transaction() as session:
            expired = session.query(Lease).filter(
                Lease.name.startswith("user-key-instance:"),
                Lease.expires_at <= self._now(session),
            ).limit(limit).all()
            for instance in expired:
                slots = session.query(Lease).filter(
                    Lease.name.startswith("user-key-slot:"),
                    Lease.owner_token == instance.owner_token,
                ).limit(limit - count + 1).all()
                for slot in slots[:limit - count]:
                    self._release_slot(session, slot)
                    count += 1
                if not slots:
                    session.delete(instance)
                if count >= limit:
                    break
        return count
