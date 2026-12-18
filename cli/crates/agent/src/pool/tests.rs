use super::*;

const NOW: i64 = 1_000_000;
fn policy() -> Policy<'static> {
    Policy {
        capacity: 2,
        warm: 1,
        template: "forge-base-local",
        revision: "tpl",
        arch: Arch::Arm64,
        online: true,
        power: Power::Ac,
        ac_only: true,
        stop: false,
    }
}
fn offer(n: i32, suffix: &str) -> Frame {
    Frame {
        v: 1,
        device_id: "device".into(),
        body: Body::Offer {
            session_epoch: 1,
            leader_epoch: 1,
            slot: n,
            lease_id: format!("lease-{suffix}"),
            command_id: format!("cmd-{suffix}"),
            generation: 1,
            arch: Arch::Arm64,
            template: "tpl".into(),
            vcpu: 2,
            memory_mib: 4096,
            disk_gib: 40,
            offer_expires_at: "1970-01-12T14:00:00Z".into(),
            hard_deadline: "1970-01-12T15:00:00Z".into(),
            quote_id: "q".into(),
            max_microcredits: 10,
        },
    }
}
fn never() -> String {
    panic!("unexpected allocation")
}
fn prepare(pool: &mut Pool, p: &Policy, name: &str) {
    for _ in 0..3 {
        let a = pool.next(p, || name.to_string()).unwrap();
        pool.complete(&a, true)
    }
    assert_eq!(pool.counts(p.capacity).ready, 1);
}

#[test]
fn two_slots_one_refill_claim_during_boot() {
    let mut pool = Pool::default();
    let p = policy();
    prepare(&mut pool, &p, "one");
    let a = offer(0, "a");
    let b = offer(1, "b");
    assert_eq!(pool.claim(&p, &a, 1, NOW, never).unwrap(), "one");
    assert_eq!(pool.claim(&p, &a, 1, NOW, never).unwrap(), "one");
    assert!(pool.claim(&p, &offer(0, "other"), 1, NOW, never).is_err());
    let check = pool.next(&p, never).unwrap();
    assert_eq!(check, Action::Check("one".into()));
    pool.complete(&check, true);
    let refill = pool.next(&p, || "two".into()).unwrap();
    assert_eq!(pool.counts(2).preparing, 1);
    assert_eq!(pool.claim(&p, &b, 1, NOW, never).unwrap(), "two");
    pool.complete(&refill, true);
    for _ in 0..2 {
        let a = pool.next(&p, never).unwrap();
        pool.complete(&a, true)
    }
    assert!(pool.next(&p, never).is_none());
    assert_eq!(pool.counts(2).claimed, 2);
    pool.reconcile(std::slice::from_ref(&b));
    let delete = pool.next(&p, never).unwrap();
    assert_eq!(delete, Action::Remove("one".into()));
    assert_eq!(pool.counts(2).vacant, 0);
    pool.complete(&delete, true);
    assert_eq!(pool.counts(2).vacant, 1);
    assert!(pool.claim(&p, &a, 1, NOW, never).is_err());
    prepare(&mut pool, &p, "three");
    assert_eq!(pool.counts(2).claimed, 1);
}

#[test]
fn limits_and_unknown_power_fail_closed() {
    let mut l = Limits {
        cpu: 6,
        memory_mib: 12288,
        disk_gib: 140,
        max_jobs: 2,
        warm: 1,
        ac_only: true,
    };
    assert_eq!(l.capacity(1).0, 2);
    l.memory_mib = 8192;
    assert_eq!(l.capacity(1), (1, "memory"));
    l.disk_gib = 79;
    assert_eq!(l.capacity(1), (0, "disk"));
    let mut pool = Pool::default();
    let mut p = policy();
    for power in [Power::Unknown, Power::Battery] {
        p.power = power;
        assert!(pool.next(&p, never).is_none());
        assert!(pool.claim(&p, &offer(0, "a"), 1, NOW, never).is_err());
    }
    p.power = Power::Ac;
    p.warm = 0;
    assert!(pool.next(&p, never).is_none());
    pool.claim(&p, &offer(0, "cold"), 1, NOW, || "cold".into())
        .unwrap();
    assert!(matches!(pool.next(&p, never), Some(Action::Clone(..))));
}

#[test]
fn drain_does_not_preempt_claim_but_stop_and_deadlines_do() {
    for stop in [true, false] {
        let mut p = policy();
        let mut pool = Pool::default();
        prepare(&mut pool, &p, "a");
        pool.claim(&p, &offer(0, "a"), 1, NOW, never).unwrap();
        let check = pool.next(&p, never).unwrap();
        pool.complete(&check, true);
        prepare(&mut pool, &p, "b");
        p.online = false;
        assert!(pool.next(&p, never).is_none());
        p.power = Power::Battery;
        pool.maintain(&p, NOW);
        let delete = pool.next(&p, never).unwrap();
        assert_eq!(delete, Action::Remove("b".into()));
        pool.complete(&delete, true);
        assert!(pool.next(&p, never).is_none());
        assert_eq!(pool.counts(2).claimed, 1);
        p.stop = stop;
        pool.maintain(&p, if stop { NOW } else { NOW + 9000 });
        assert_eq!(pool.next(&p, never), Some(Action::Remove("a".into())));
    }
}

#[test]
fn cancel_mid_clone_and_failed_removal() {
    let mut pool = Pool::default();
    let p = policy();
    let action = pool.next(&p, || "a".into()).unwrap();
    pool.paused = true;
    pool.maintain(&p, NOW);
    pool.complete(&action, true);
    let delete = pool.next(&p, never).unwrap();
    assert_eq!(delete, Action::Remove("a".into()));
    pool.complete(&delete, false);
    pool.paused = false;
    assert_eq!(pool.counts(2).quarantined, 1);
    assert!(pool.next(&p, never).is_none());
    pool.recover(&BTreeMap::from([("foreign".into(), "Running".into())]));
    assert!(pool.slots.is_empty());
}

#[test]
fn restart_rechecks_known_vms_and_quarantines_uncertain_creates() {
    let dir = tempfile::tempdir().unwrap();
    let db = Journal::open(dir.path(), "device").unwrap();
    let mut pool = db.load("device").unwrap();
    let p = policy();
    prepare(&mut pool, &p, "a");
    let a = offer(0, "a");
    pool.claim(&p, &a, 1, NOW, never).unwrap();
    let check = pool.next(&p, never).unwrap();
    pool.complete(&check, true);
    let clone = pool.next(&p, || "b".into()).unwrap();
    pool.complete(&clone, false);
    db.save(&pool).unwrap();
    drop(db);
    let mut pool = Journal::open(dir.path(), "device")
        .unwrap()
        .load("device")
        .unwrap();
    pool.recover(&BTreeMap::from([
        ("a".into(), "Running".into()),
        ("b".into(), "Running".into()),
        ("c".into(), "Running".into()),
    ]));
    pool.reconcile(std::slice::from_ref(&a));
    assert_eq!(pool.slots.len(), 2);
    assert_eq!(pool.slots[&1].stage, Stage::Quarantined);
    assert!(
        pool.clear_missing("b", &BTreeMap::from([("b".into(), "Running".into())]))
            .is_err()
    );
    assert!(pool.clear_missing("a", &BTreeMap::new()).is_err());
    assert!(pool.clear_missing("b", &BTreeMap::new()).is_ok());
    assert_eq!(pool.claim(&p, &a, 1, NOW, never).unwrap(), "a");
    let check = pool.next(&p, never).unwrap();
    assert_eq!(check, Action::Check("a".into()));
    pool.complete(&check, false);
    assert_eq!(pool.next(&p, never), Some(Action::Remove("a".into())));
}

#[test]
fn shrink_and_rotate_never_overfill() {
    let mut pool = Pool::default();
    let mut p = policy();
    p.warm = 100;
    prepare(&mut pool, &p, "first");
    for _ in 0..3 {
        let a = pool.next(&p, || "second".into()).unwrap();
        pool.complete(&a, true);
    }
    assert_eq!(pool.counts(2).ready, 2);
    assert_eq!(pool.next(&p, never), None);
    p.capacity = 1;
    pool.maintain(&p, NOW);
    let retire = pool.next(&p, never).unwrap();
    pool.complete(&retire, true);
    assert_eq!(pool.counts(1).ready, 1);
    p.template = "next";
    pool.maintain(&p, NOW);
    assert_eq!(pool.counts(1).retiring, 1);
}

#[test]
fn snapshots_require_one_leader_and_addressable_slots() {
    let a = offer(0, "a");
    let mut b = offer(1, "b");
    assert!(Pool::validate_snapshot(
        &[a.clone(), b.clone()],
        "device",
        1
    ));
    if let Body::Offer { leader_epoch, .. } = &mut b.body {
        *leader_epoch = 2;
    }
    assert!(!Pool::validate_snapshot(&[a, b], "device", 1));
    assert!(!Pool::validate_snapshot(
        &[offer(32, "overflow")],
        "device",
        1
    ));
}

#[test]
fn stale_snapshot_cannot_tear_down_a_new_claim() {
    let mut pool = Pool::default();
    let p = policy();
    let mut current = offer(0, "next");
    if let Body::Offer {
        generation,
        leader_epoch,
        ..
    } = &mut current.body
    {
        *generation = 2;
        *leader_epoch = 2;
    }
    pool.claim(&p, &current, 1, NOW, || "current".into())
        .unwrap();
    assert!(!pool.reconcile(&[offer(0, "old")]));
    assert!(!Pool::validate_snapshot(
        &[current.clone(), current.clone()],
        "device",
        1
    ));
    assert!(!Pool::validate_snapshot(
        std::slice::from_ref(&current),
        "device",
        2
    ));
    assert_eq!(pool.counts(2).claimed, 1);
    assert_eq!(pool.claim(&p, &current, 1, NOW, never).unwrap(), "current");
}

#[test]
fn pause_and_cancel_during_create_never_recycle_a_claimed_vm() {
    let mut pool = Pool::default();
    let p = policy();
    let action = pool.next(&p, || "clone".into()).unwrap();
    pool.claim(&p, &offer(1, "one"), 1, NOW, never).unwrap();
    pool.reconcile(&[]);
    pool.complete(&action, true);
    assert_eq!(pool.next(&p, never), Some(Action::Remove("clone".into())));
}

#[test]
fn launch_once_and_retire_after_exit_or_interrupted_start() {
    for warm in [0, 1] {
        let dir = tempfile::tempdir().unwrap();
        let journal = Journal::open(dir.path(), "device").unwrap();
        let mut pool = Pool::default();
        let mut p = policy();
        p.capacity = 1;
        p.warm = warm;
        if warm == 1 {
            prepare(&mut pool, &p, "guest");
        }
        let frame = offer(0, "job");
        pool.claim(&p, &frame, 1, NOW, || "guest".into()).unwrap();
        assert!(
            pool.begin_launch(&p, &frame, "cmd-job", "guest", NOW)
                .is_none()
        );
        while let Some(action) = pool.next(&p, never) {
            pool.complete(&action, true)
        }
        assert!(
            pool.begin_launch(&p, &frame, "wrong", "guest", NOW)
                .is_none()
        );
        assert!(
            pool.begin_launch(&p, &frame, "cmd-job", "other", NOW)
                .is_none()
        );
        assert!(
            pool.begin_launch(&p, &frame, "cmd-job", "guest", NOW)
                .is_some()
        );
        journal.save(&pool).unwrap();
        let mut recovering = journal.load("device").unwrap();
        recovering.recover(&BTreeMap::from([("guest".into(), "Running".into())]));
        assert_eq!(
            recovering.next(&p, never),
            Some(Action::Remove("guest".into()))
        );
        pool.runner_status("guest", true);
        pool.recover(&BTreeMap::from([("guest".into(), "Running".into())]));
        assert_eq!(pool.slots[&0].stage, Stage::Running);
        assert!(
            pool.begin_launch(&p, &frame, "cmd-job", "guest", NOW)
                .is_none()
        );
        pool.runner_status("guest", false);
        let removal = pool.next(&p, never).unwrap();
        assert_eq!(removal, Action::Remove("guest".into()));
        pool.complete(&removal, true);
        assert!(pool.claim(&p, &frame, 1, NOW, never).is_err());
        if warm == 1 {
            prepare(&mut pool, &p, "replacement");
        } else {
            assert!(pool.next(&p, never).is_none());
        }
    }
}

#[test]
fn network_launch_targets_only_the_selected_claim() {
    let mut pool = Pool::default();
    let p = policy();
    let a = offer(0, "a");
    let b = offer(1, "b");
    let snapshot = [a.clone(), b.clone()];
    assert!(Pool::validate_snapshot(&snapshot, "device", 1));
    assert!(pool.reconcile(&snapshot));
    for (frame, name) in [(&a, "first"), (&b, "second")] {
        pool.claim(&p, frame, 1, NOW, || name.into()).unwrap();
        for _ in 0..3 {
            let action = pool.next(&p, never).unwrap();
            pool.complete(&action, true);
        }
    }
    assert!(pool.begin_launch(&p, &a, "cmd-b", "second", NOW).is_none());
    assert!(pool.begin_launch(&p, &b, "cmd-b", "second", NOW).is_some());
    pool.runner_status("second", true);
    assert_eq!(pool.slots[&0].stage, Stage::Ready);
    assert_eq!(pool.slots[&1].stage, Stage::Running);
    assert!(pool.reconcile(std::slice::from_ref(&b)));
    assert_eq!(pool.slots[&0].stage, Stage::Retiring);
    assert_eq!(pool.slots[&1].stage, Stage::Running);
    assert!(pool.begin_launch(&p, &b, "cmd-b", "second", NOW).is_none());
}

#[test]
fn remote_drain_preserves_busy_guest_and_local_pause() {
    let mut pool = Pool::default();
    let p = policy();
    prepare(&mut pool, &p, "first");
    pool.claim(&p, &offer(0, "a"), 1, NOW, never).unwrap();
    let check = pool.next(&p, never).unwrap();
    pool.complete(&check, true);
    prepare(&mut pool, &p, "second");
    pool.draining = true;
    pool.maintain(&p, NOW);
    assert!(!p.enabled(&pool));
    assert_eq!(pool.slots[&0].stage, Stage::Ready);
    assert_eq!(pool.slots[&1].stage, Stage::Retiring);
    pool.paused = true;
    pool.draining = false;
    assert!(!p.enabled(&pool));
}
