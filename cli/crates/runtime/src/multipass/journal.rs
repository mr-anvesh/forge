//! This journal owns qualification candidates and probes only. A pending
//! create is not proof of ownership, even if its name later appears in list.
use std::fs::{self, File};
use std::path::Path;

use super::{Error, Host, REVISION, Result};
use rusqlite::{Connection, params};

pub(super) struct Journal {
    db: Connection,
    lock: File,
}

impl Drop for Journal {
    fn drop(&mut self) {
        // A concurrent process spawn can briefly inherit a duplicate file
        // descriptor. Release the lock before another supervisor opens it.
        let _ = self.lock.unlock();
    }
}

#[derive(Debug)]
pub(super) struct Entry {
    pub name: String,
    pub confirmed: bool,
}

impl Journal {
    pub fn open(dir: &Path, host: &Host) -> Result<Self> {
        fs::create_dir_all(dir)?;
        let lock = File::options()
            .create(true)
            .truncate(false)
            .read(true)
            .write(true)
            .open(dir.join("qualification.lock"))?;
        lock.try_lock()
            .map_err(|e| Error::Uncertain(format!("qualification lock: {e}")))?;
        let db = Connection::open(dir.join("qualification.sqlite3"))?;
        db.execute_batch(
            "
        PRAGMA synchronous=FULL;
        CREATE TABLE IF NOT EXISTS instances (
            name TEXT PRIMARY KEY,
            revision TEXT NOT NULL,
            driver TEXT NOT NULL,
            role TEXT NOT NULL CHECK (role IN ('candidate','probe')),
            state TEXT NOT NULL CHECK (state IN ('pending','created','qualified')),
            report TEXT,
            created_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP
        );",
        )?;
        let wrong_driver: bool = db.query_row(
            "SELECT EXISTS(SELECT 1 FROM instances WHERE state!='qualified' AND driver!=?1)",
            [&host.driver],
            |row| row.get(0),
        )?;
        if wrong_driver {
            return Err(Error::Uncertain(
                "unfinished work belongs to another Multipass driver".into(),
            ));
        }
        Ok(Self { db, lock })
    }

    pub fn new_name(&self, candidate: bool) -> Result<String> {
        let prefix = if candidate {
            "forge-base"
        } else {
            "forge-probe"
        };
        let suffix: String = self
            .db
            .query_row("SELECT lower(hex(randomblob(10)))", [], |r| r.get(0))?;
        Ok(format!("{prefix}-{suffix}"))
    }

    pub fn qualified(&self, driver: &str) -> Result<Vec<String>> {
        let mut stmt = self.db.prepare(
            "SELECT name FROM instances WHERE state='qualified' AND revision=?1 AND driver=?2 ORDER BY rowid DESC"
        )?;
        Ok(stmt
            .query_map(params![REVISION, driver], |r| r.get(0))?
            .collect::<rusqlite::Result<_>>()?)
    }

    pub fn retained(
        &self,
        driver: &str,
        inventory: &std::collections::BTreeMap<String, String>,
    ) -> Result<u32> {
        let mut stmt = self
            .db
            .prepare("SELECT name FROM instances WHERE state='qualified' AND driver=?1")?;
        let names = stmt.query_map([driver], |row| row.get::<_, String>(0))?;
        let mut count = 0;
        for name in names {
            if inventory.contains_key(&name?) {
                count += 1;
            }
        }
        Ok(count)
    }

    pub fn intent(&self, name: &str, candidate: bool, driver: &str) -> Result<()> {
        let role = if candidate { "candidate" } else { "probe" };
        self.db.execute(
            "INSERT INTO instances(name,revision,driver,role,state) VALUES(?1,?2,?3,?4,'pending')",
            params![name, REVISION, driver, role],
        )?;
        Ok(())
    }

    pub fn created(&self, name: &str) -> Result<()> {
        let changed = self.db.execute(
            "UPDATE instances SET state='created' WHERE name=?1 AND state='pending'",
            [name],
        )?;
        if changed != 1 {
            return Err(Error::Uncertain(format!(
                "missing creation intent for {name}"
            )));
        }
        Ok(())
    }

    pub fn promote(&self, name: &str, report: &str) -> Result<()> {
        let changed = self.db.execute(
            "UPDATE instances SET state='qualified', report=?2
             WHERE name=?1 AND role='candidate' AND state='created'",
            params![name, report],
        )?;
        if changed != 1 {
            return Err(Error::Uncertain(format!("unknown template {name}")));
        }
        Ok(())
    }

    pub fn unfinished(&self) -> Result<Vec<Entry>> {
        let mut stmt = self.db.prepare(
            "SELECT name, state='created' FROM instances
             WHERE state!='qualified' ORDER BY rowid DESC",
        )?;
        let rows = stmt.query_map([], |r| {
            Ok(Entry {
                name: r.get(0)?,
                confirmed: r.get(1)?,
            })
        })?;
        Ok(rows.collect::<rusqlite::Result<_>>()?)
    }

    pub fn forget(&self, name: &str) -> Result<()> {
        self.db.execute(
            "DELETE FROM instances WHERE name=?1 AND state!='qualified'",
            [name],
        )?;
        Ok(())
    }
}
