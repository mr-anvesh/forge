use super::{
    Result, control,
    login::{self, Credentials},
    transport::{self, Event},
};
use forge_agent::{
    Arch, Body, Frame,
    pool::{Action, Journal, Limits, Policy, Pool, Power, Stage},
};
use forge_runtime::multipass::{Local, REVISION, Runtime};
use serde_json::json;
use std::{
    env,
    fs::File,
    path::Path,
    sync::{
        atomic::{AtomicBool, Ordering},
        mpsc,
    },
    thread,
    time::{Duration, Instant},
};
use time::OffsetDateTime;

pub fn lock(dir: &Path) -> Result<File> {
    login::private_dir(dir)?;
    let f = File::options()
        .read(true)
        .write(true)
        .create(true)
        .truncate(false)
        .open(dir.join("supervisor.lock"))?;
    f.try_lock()
        .map_err(|_| "a supervisor or VM command is already running")?;
    Ok(f)
}

pub fn limits(args: &[String]) -> Result<Limits> {
    let mut l = Limits {
        cpu: 0,
        memory_mib: 0,
        disk_gib: 0,
        max_jobs: 0,
        warm: 1,
        ac_only: false,
    };
    let mut args = args.iter();
    while let Some(flag) = args.next() {
        if flag == "--allow-jobs" {
            continue;
        }
        if flag == "--ac-only" {
            l.ac_only = true;
            continue;
        }
        let v = args.next().ok_or("missing limit value")?;
        match flag.as_str() {
            "--cpu" => l.cpu = v.parse()?,
            "--memory" => {
                l.memory_mib = v
                    .strip_suffix("GiB")
                    .ok_or("expected memory in GiB")?
                    .parse::<u32>()?
                    .checked_mul(1024)
                    .ok_or("memory overflow")?
            }
            "--disk" => {
                l.disk_gib = v
                    .strip_suffix("GiB")
                    .ok_or("expected disk in GiB")?
                    .parse()?
            }
            "--max-jobs" => l.max_jobs = v.parse()?,
            "--warm-vms" => l.warm = v.parse()?,
            _ => return Err(format!("unknown option {flag}").into()),
        }
    }
    if l.capacity(1).0 == 0 {
        return Err("set --cpu, --memory, --disk and --max-jobs for at least one 2 CPU, 5 GiB, 80 GiB disk slot".into());
    }
    Ok(l)
}

static EXIT: AtomicBool = AtomicBool::new(false);
#[cfg(unix)]
extern "C" fn interrupt(_: libc::c_int) {
    EXIT.store(true, Ordering::Relaxed);
}

fn random_name() -> String {
    format!("forge-pool-{}", login::secret::<12>())
}

enum Work {
    Inspect,
    Apply(Action),
    Launch(transport::Launch, u64),
    Probe(String),
    Sample(String),
}

enum Outcome {
    Inventory(forge_runtime::multipass::Result<std::collections::BTreeMap<String, String>>),
    Completed(Action, Option<String>),
    Runner(String, Option<bool>),
    Sample(String, Option<(u64, u64)>),
}

fn work(mut runtime: Runtime<Local>) -> (mpsc::Sender<Work>, mpsc::Receiver<Outcome>) {
    let (request, queue) = mpsc::channel::<Work>();
    let (done, events) = mpsc::channel();
    thread::spawn(move || {
        for task in queue {
            let job = match task {
                Work::Apply(job) => job,
                Work::Inspect => {
                    if done.send(Outcome::Inventory(runtime.inventory())).is_err() {
                        break;
                    }
                    continue;
                }
                Work::Launch(launch, remaining) => {
                    let active = runtime
                        .launch(&launch.vm, launch.jit_config, remaining)
                        .is_ok();
                    if done.send(Outcome::Runner(launch.vm, Some(active))).is_err() {
                        break;
                    }
                    continue;
                }
                Work::Sample(name) => {
                    let usage = runtime.usage(&name);
                    if done.send(Outcome::Sample(name, usage)).is_err() {
                        break;
                    }
                    continue;
                }
                Work::Probe(name) => {
                    let active = runtime.runner_active(&name).ok();
                    if done.send(Outcome::Runner(name, active)).is_err() {
                        break;
                    }
                    continue;
                }
            };
            let result = match &job {
                Action::Clone(base, name) if *base == runtime.template => runtime.clone_guest(name),
                Action::Clone(_, _) => Err(forge_runtime::multipass::Error::Check(
                    "template changed".into(),
                )),
                Action::Start(n) => runtime.boot(n),
                Action::Check(n) => runtime.check(n),
                Action::Remove(n) => runtime.destroy(n),
            };
            if done
                .send(Outcome::Completed(job, result.err().map(|e| e.to_string())))
                .is_err()
            {
                break;
            }
        }
    });
    (request, events)
}

fn inventory(
    pool: &Pool,
    p: &Policy,
    limits: Limits,
    driver: &str,
    device: &str,
    epoch: i32,
    allow_jobs: bool,
) -> (serde_json::Value, Frame) {
    let n = pool.counts(p.capacity);
    let slots: Vec<_> = pool
        .slots
        .iter()
        .map(|(slot, v)| json!({"slot":slot,"vm":v.name,"stage":v.stage,"claim":v.claim}))
        .collect();
    let mut inv = json!({
        "v":1,"type":"inventory","session_epoch":epoch,"device_id":device,"slots":slots,
        "template":p.revision,"power":p.power,"driver":driver,"accepting":p.enabled(pool),"limits":limits
    });
    if allow_jobs {
        inv["runner"] = json!(true);
    }
    let heartbeat = Frame {
        v: 1,
        device_id: device.to_owned(),
        body: Body::Heartbeat {
            session_epoch: epoch,
            seq: 1,
            arch: p.arch.clone(),
            driver: driver.into(),
            template: p.revision.into(),
            capacity: p.capacity.max(pool.slots.len() as u32) as i32,
            preparing: n.preparing as i32,
            ready: n.ready as i32,
            claimed: n.claimed as i32,
            retiring: (n.retiring + n.quarantined) as i32,
        },
    };
    (inv, heartbeat)
}

pub fn run(dir: &Path, limits: Limits, allow_jobs: bool) -> Result<()> {
    let _lock = lock(dir)?;
    let auth = Credentials::read(dir)?;
    let device = auth.device_id.clone();
    let mut runtime = Runtime::open(Local, dir)?;
    let template = runtime.template.clone();
    let driver = runtime.driver().to_owned();
    let mut budget = limits;
    budget.cpu = budget
        .cpu
        .min(thread::available_parallelism()?.get() as u32);
    let retained = runtime.retained;
    let arch = match env::consts::ARCH {
        "aarch64" => Arch::Arm64,
        "x86_64" => Arch::X64,
        _ => return Err("unsupported architecture".into()),
    };
    let journal = Journal::open(dir, &device)?;
    let mut pool = journal.load(&device)?;
    pool.recover(&runtime.inventory()?);
    journal.save(&pool)?;
    let storage = env::var_os("FORGE_STORAGE_PATH")
        .map(std::path::PathBuf::from)
        .unwrap_or_else(|| dir.to_path_buf());
    let (tx, requests) = mpsc::channel();
    let _ipc = control::listen(dir, tx)?;
    let network = transport::start(auth);
    let (worker, events) = work(runtime);
    #[cfg(unix)]
    unsafe {
        libc::signal(libc::SIGINT, interrupt as *const () as libc::sighandler_t);
        libc::signal(libc::SIGTERM, interrupt as *const () as libc::sighandler_t);
    }
    let mut inflight = false;
    // The VM worker is serial. A ready guest may receive its one-use
    // credential while a different guest is booting. Keep it in RAM only.
    let mut launches = std::collections::VecDeque::new();
    let mut next_sample = Instant::now();
    let mut last_sample = None::<String>;
    let mut usage = std::collections::BTreeMap::<String, ((u64, u64), (u64, u64))>::new();
    let mut last_probe = None::<String>;
    let mut inspect = false;
    let mut first_connection = true;
    let mut last_sync = None::<Instant>;
    let mut power = Power::Unknown;
    let mut next_probe = Instant::now();
    let mut next_runner_probe = Instant::now();
    let mut capacity = 0;
    let mut limiting = "unknown";
    let mut stop = false;
    let mut last_error = None::<String>;
    // Only send fixed diagnostic codes, never stderr, guest data or secrets.
    let mut diagnostic = None::<(&str, Instant)>;
    let mut retry = Instant::now();
    let mut previous = OffsetDateTime::now_utc().unix_timestamp();
    eprintln!(
        "Forge supervisor started for {device}. Use forge status or forge stop in another terminal."
    );
    loop {
        let now = OffsetDateTime::now_utc().unix_timestamp();
        if now.abs_diff(previous) > 30 {
            last_sync = None;
            inspect = true;
            next_probe = Instant::now();
        }
        previous = now;
        stop |= EXIT.load(Ordering::Relaxed);
        let mut dirty = false;
        if let Ok(outcome) = events.try_recv() {
            inflight = false;
            match outcome {
                Outcome::Sample(name, sample) => {
                    if let Some(current) = sample {
                        usage.entry(name).or_insert((current, current)).1 = current;
                    }
                    next_sample = Instant::now() + Duration::from_secs(10);
                }
                Outcome::Runner(name, active) => {
                    if let Some(active) = active {
                        if !active
                            && pool
                                .slots
                                .values()
                                .any(|vm| vm.name == name && vm.stage == Stage::Launching)
                        {
                            diagnostic = Some(("runner_launch", Instant::now()));
                        }
                        pool.runner_status(&name, active)
                    } else {
                        diagnostic = Some(("runner_probe", Instant::now()));
                        last_error = Some("runner state unavailable".into())
                    }
                    next_runner_probe = Instant::now() + Duration::from_secs(5);
                }
                Outcome::Inventory(Ok(names)) => {
                    pool.recover(&names);
                    inspect = false;
                }
                Outcome::Inventory(Err(e)) => {
                    diagnostic = Some(("inventory", Instant::now()));
                    last_error = Some(e.to_string());
                    retry = Instant::now() + Duration::from_secs(10);
                }
                Outcome::Completed(job, error) => {
                    pool.complete(&job, error.is_none());
                    if let Some(e) = error {
                        let code = match &job {
                            Action::Clone(..) => "clone",
                            Action::Start(_) => "boot",
                            Action::Check(_) => "health_check",
                            Action::Remove(_) => "cleanup",
                        };
                        diagnostic = Some((code, Instant::now()));
                        eprintln!("{}: {e}", job.name());
                        last_error = Some(e);
                        retry = Instant::now() + Duration::from_secs(10);
                    }
                }
            }
            next_probe = Instant::now();
            dirty = true;
        }
        if Instant::now() >= next_probe {
            if limits.ac_only {
                power = control::power()
            }
            let free_disk = fs2::available_space(&storage).unwrap_or(0) >> 30;
            let occupied = pool.slots.len() as u32;
            let available = control::available_mib().unwrap_or(0);
            let (total, limit) = budget.capacity(retained);
            (capacity, limiting) = [
                (total, limit),
                (
                    occupied.saturating_add(available.saturating_sub(1024) / 4608),
                    "free_memory",
                ),
                (
                    occupied.saturating_add((free_disk.saturating_sub(8) / 40) as u32),
                    "free_disk",
                ),
            ]
            .into_iter()
            .min_by_key(|c| c.0)
            .unwrap();
            next_probe = Instant::now() + Duration::from_secs(5);
        }
        let mut p = Policy {
            capacity,
            warm: limits.warm,
            template: &template,
            revision: REVISION,
            arch: arch.clone(),
            online: !inspect
                && last_sync.is_some_and(|last| last.elapsed() < Duration::from_secs(40)),
            power,
            ac_only: limits.ac_only,
            stop,
        };
        let before = pool.counts(capacity);
        pool.maintain(&p, now);
        while let Ok(event) = network.try_recv() {
            match event {
                Event::Connected => {
                    if !first_connection {
                        inspect = true;
                    }
                    first_connection = false;
                    p.online = false;
                    last_sync = None;
                }
                Event::Offline => {
                    launches.clear();
                    p.online = false;
                    last_sync = None;
                }
                Event::Revoked => {
                    launches.clear();
                    p.stop = true;
                    stop = true;
                    last_sync = None;
                }
                Event::Sync(epoch, offers, launch, drain) => {
                    if inspect || (!allow_jobs && !offers.is_empty()) {
                        continue;
                    }
                    if !pool.reconcile(&offers) {
                        last_sync = None;
                        p.online = false;
                        last_error = Some("stale assignment snapshot".into());
                        continue;
                    }
                    pool.draining = drain;
                    last_sync = Some(Instant::now());
                    p.online = true;
                    for offer in &offers {
                        if let Err(reason) = pool.claim(&p, offer, epoch, now, random_name) {
                            last_error = Some(format!("offer declined: {reason}"));
                        }
                    }
                    if let Some(launch) = launch
                        && let Some(offer) = offers.into_iter().find(|o| matches!(&o.body, Body::Offer{command_id,..} if *command_id==launch.command_id))
                        && launches.len() < limits.max_jobs as usize
                    {
                        launches.push_back((offer,launch));
                    }
                    dirty = true;
                }
                Event::Inventory(epoch, reply) => {
                    let (mut inv, heartbeat) =
                        inventory(&pool, &p, limits, &driver, &device, epoch, allow_jobs);
                    usage.retain(|name, _| pool.slots.values().any(|vm| vm.name == *name));
                    if !usage.is_empty() {
                        let (memory, disk) =
                            usage
                                .values()
                                .fold((0u64, 0u64), |(m, d), (base, current)| {
                                    (
                                        m.saturating_add(current.0.saturating_sub(base.0)),
                                        d.saturating_add(current.1.saturating_sub(base.1)),
                                    )
                                });
                        inv["growth"] = json!({"memory_bytes":memory.min(1<<52),"disk_bytes":disk.min(1<<52),"samples":usage.len()});
                    }
                    if let Some((code, at)) = diagnostic.take()
                        && at.elapsed() < Duration::from_secs(60)
                    {
                        inv["diagnostic"] = json!(code);
                    }
                    let _ = reply.send((inv, heartbeat));
                }
            }
        }
        let control = requests.try_recv().ok();
        if let Some(req) = &control {
            match req.command.as_str() {
                "pause" => pool.paused = true,
                "resume" if pool.paused => {
                    pool.paused = false;
                    inspect = true;
                    p.online = false;
                    last_sync = None;
                    next_probe = Instant::now();
                }
                "stop" => {
                    stop = true;
                    p.stop = true;
                }
                _ => (),
            }
            dirty = true;
        }
        pool.maintain(&p, now);
        while !inflight && let Some((offer, launch)) = launches.pop_front() {
            if let Some(remaining) =
                pool.begin_launch(&p, &offer, &launch.command_id, &launch.vm, now)
            {
                journal.save(&pool)?;
                worker.send(Work::Launch(launch, remaining))?;
                inflight = true;
            }
        }
        let action = if !inflight && (stop || Instant::now() >= retry) {
            pool.next(&p, random_name)
        } else {
            None
        };
        let counts = pool.counts(capacity);
        if dirty || before.retiring != counts.retiring || action.is_some() {
            journal.save(&pool)?
        }
        if let Some(job) = action {
            worker.send(Work::Apply(job))?;
            inflight = true;
        } else if inspect && !stop && !inflight && Instant::now() >= retry {
            worker.send(Work::Inspect)?;
            inflight = true;
        }
        if !inflight
            && Instant::now() >= next_runner_probe
            && let Some(vm) = pool
                .slots
                .values()
                .filter(|vm| vm.stage == Stage::Running)
                .min_by_key(|vm| {
                    (
                        last_probe.as_ref().is_some_and(|last| vm.name <= *last),
                        &vm.name,
                    )
                })
        {
            last_probe = Some(vm.name.clone());
            worker.send(Work::Probe(vm.name.clone()))?;
            inflight = true;
        }
        if !inflight
            && !stop
            && !inspect
            && Instant::now() >= next_sample
            && let Some(vm) = pool
                .slots
                .values()
                .filter(|vm| vm.owned && matches!(vm.stage, Stage::Ready | Stage::Running))
                .min_by_key(|vm| {
                    (
                        last_sample.as_ref().is_some_and(|last| vm.name <= *last),
                        &vm.name,
                    )
                })
        {
            last_sample = Some(vm.name.clone());
            worker.send(Work::Sample(vm.name.clone()))?;
            inflight = true;
        }
        if let Some(req) = control {
            let reason = if stop {
                "stopping"
            } else if pool.draining {
                "draining"
            } else if pool.paused {
                "paused"
            } else if !p.power_ok() {
                "ac_power_required"
            } else if !p.online {
                "disconnected"
            } else if counts.quarantined > 0 {
                "quarantined"
            } else {
                limiting
            };
            let status = json!({
                "device_id":device, "online":p.online, "paused":pool.paused, "draining":pool.draining, "stopping":stop,
                "power":power, "ac_only":limits.ac_only, "accepting":p.enabled(&pool),
                "capacity":capacity, "allow_jobs":allow_jobs,"warm_target":limits.warm, "limiting":reason,
                "slots":counts, "last_error":last_error, "instances":pool.slots,
                "driver":driver, "template":REVISION, "source":template, "limits":limits
            });
            let _ = req.reply.send(status.to_string());
            thread::sleep(Duration::from_millis(30));
        }
        if stop && !inflight {
            if pool.slots.values().any(|v| v.stage == Stage::Quarantined) {
                return Err("quarantined VMs need operator reconciliation".into());
            }
            return Ok(());
        }
        thread::sleep(Duration::from_millis(100));
    }
}
