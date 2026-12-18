// For each raw deflate file: its size, plain text size, preflate corrections
// size, then analysis (with verification, one thread) and recreate time,
// wall and CPU seconds, tab-separated.
// Per raw deflate file: preflate corrections size, analysis (verify on, one thread) and recreate time.
use preflate_rs::{preflate_whole_deflate_stream, recreate_whole_deflate_stream, PreflateConfig};
use std::time::Instant;
#[repr(C)]
struct Tv { s: i64, us: i32 }
#[repr(C)]
struct Ru { utime: Tv, stime: Tv, rest: [i64; 14] }
extern "C" { fn getrusage(who: i32, r: *mut Ru) -> i32; }
fn cpu() -> f64 {
    let mut r = Ru { utime: Tv { s: 0, us: 0 }, stime: Tv { s: 0, us: 0 }, rest: [0; 14] };
    unsafe { getrusage(0, &mut r) };
    r.utime.s as f64 + r.utime.us as f64 / 1e6 + r.stime.s as f64 + r.stime.us as f64 / 1e6
}
fn main() {
    let mut cfg = PreflateConfig::default();
    cfg.verify_compression = true;
    cfg.parallel = false;
    cfg.verify_in_background = false;
    cfg.compression_effort_limit = None;
    for path in std::env::args().skip(1) {
        let comp = std::fs::read(&path).unwrap();
        let t = Instant::now(); let c0 = cpu();
        match preflate_whole_deflate_stream(&comp, &cfg) {
            Ok((r, plain)) => {
                let ta = t.elapsed().as_secs_f64(); let ca = cpu() - c0;
                let p = plain.text().to_vec();
                let t2 = Instant::now(); let c1 = cpu();
                let re = recreate_whole_deflate_stream(&p, &r.corrections).unwrap();
                let tr = t2.elapsed().as_secs_f64(); let cr = cpu() - c1;
                assert!(re == comp[..r.compressed_size]);
                println!("{}\t{}\t{}\t{}\t{:.4}\t{:.4}\t{:.4}\t{:.4}", path, comp.len(), p.len(), r.corrections.len(), ta, tr, ca, cr);
            }
            Err(e) => println!("{}\t{}\t0\t-1\t0\t0\t{:?}", path, comp.len(), e),
        }
    }
}
