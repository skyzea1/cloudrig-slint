use std::fs;
use std::path::PathBuf;

#[allow(dead_code)]
mod build_version;

#[allow(dead_code)]
mod win_icon {
    use std::fs;
    use std::path::Path;

    fn clamp(v: f32, lo: f32, hi: f32) -> f32 {
        v.clamp(lo, hi)
    }

    fn smoothstep(edge0: f32, edge1: f32, x: f32) -> f32 {
        let t = clamp((x - edge0) / (edge1 - edge0), 0.0, 1.0);
        t * t * (3.0 - 2.0 * t)
    }

    fn lerp(a: f32, b: f32, t: f32) -> f32 {
        a + (b - a) * t
    }

    fn sd_rounded_box(px: f32, py: f32, bx: f32, by: f32, r: f32) -> f32 {
        let qx = px.abs() - bx + r;
        let qy = py.abs() - by + r;
        qx.max(0.0).hypot(qy.max(0.0)) + qx.max(qy).min(0.0) - r
    }

    fn sd_circle(px: f32, py: f32, cx: f32, cy: f32, r: f32) -> f32 {
        (px - cx).hypot(py - cy) - r
    }

    #[allow(clippy::too_many_arguments)]
    fn sd_triangle(px: f32, py: f32, ax: f32, ay: f32, bx: f32, by: f32, cx: f32, cy: f32) -> f32 {
        let (e0x, e0y) = (bx - ax, by - ay);
        let (e1x, e1y) = (cx - bx, cy - by);
        let (e2x, e2y) = (ax - cx, ay - cy);
        let (v0x, v0y) = (px - ax, py - ay);
        let (v1x, v1y) = (px - bx, py - by);
        let (v2x, v2y) = (px - cx, py - cy);

        let t0 = clamp(
            (v0x * e0x + v0y * e0y) / (e0x * e0x + e0y * e0y + 1e-12),
            0.0,
            1.0,
        );
        let t1 = clamp(
            (v1x * e1x + v1y * e1y) / (e1x * e1x + e1y * e1y + 1e-12),
            0.0,
            1.0,
        );
        let t2 = clamp(
            (v2x * e2x + v2y * e2y) / (e2x * e2x + e2y * e2y + 1e-12),
            0.0,
            1.0,
        );

        let (pq0x, pq0y) = (v0x - e0x * t0, v0y - e0y * t0);
        let (pq1x, pq1y) = (v1x - e1x * t1, v1y - e1y * t1);
        let (pq2x, pq2y) = (v2x - e2x * t2, v2y - e2y * t2);

        let s = if (e0x * e2y - e0y * e2x) >= 0.0 {
            1.0
        } else {
            -1.0
        };
        let d0 = pq0x * pq0x + pq0y * pq0y;
        let d1 = pq1x * pq1x + pq1y * pq1y;
        let d2 = pq2x * pq2x + pq2y * pq2y;
        let c0 = s * (v0x * e0y - v0y * e0x);
        let c1 = s * (v1x * e1y - v1y * e1x);
        let c2 = s * (v2x * e2y - v2y * e2x);
        let d = d0.min(d1).min(d2);
        let c = c0.min(c1).min(c2);
        if c > 0.0 {
            -d.sqrt()
        } else {
            d.sqrt()
        }
    }

    fn blend(bg: [f32; 4], fg: [f32; 3], alpha: f32) -> [f32; 4] {
        let a = clamp(alpha, 0.0, 1.0);
        [
            lerp(bg[0], fg[0], a),
            lerp(bg[1], fg[1], a),
            lerp(bg[2], fg[2], a),
            clamp(bg[3] + a * (1.0 - bg[3]), 0.0, 1.0),
        ]
    }

    pub fn render_rgba(size: usize) -> Vec<u8> {
        let mut out = vec![0u8; size * size * 4];
        let aa = 1.8 / (size as f32);
        for y in 0..size {
            let ny = ((y as f32 + 0.5) / size as f32) * 2.0 - 1.0;
            for x in 0..size {
                let nx = ((x as f32 + 0.5) / size as f32) * 2.0 - 1.0;
                let d_bg = sd_rounded_box(nx, ny, 0.92, 0.92, 0.34);
                let bg_alpha = 1.0 - smoothstep(-aa, aa, d_bg);
                if bg_alpha <= 0.001 {
                    continue;
                }
                let gt = clamp((ny + 1.0) * 0.5, 0.0, 1.0);
                let glow = (-((nx * nx + (ny + 0.15) * (ny + 0.15)) * 2.2)).exp() * 0.28;
                let mut col = [
                    lerp(15.0, 26.0, gt) + glow * 35.0,
                    lerp(23.0, 38.0, gt) + glow * 85.0,
                    lerp(42.0, 66.0, gt) + glow * 165.0,
                    bg_alpha,
                ];

                let rim = (1.0 - smoothstep(0.0, aa * 2.5, (d_bg + 0.035).abs())) * 0.35 * bg_alpha;
                col = blend(col, [56.0, 189.0, 248.0], rim);

                let c1 = sd_circle(nx, ny, -0.34, 0.14, 0.24);
                let c2 = sd_circle(nx, ny, -0.06, -0.06, 0.34);
                let c3 = sd_circle(nx, ny, 0.28, 0.06, 0.26);
                let c4 = sd_rounded_box(nx, ny - 0.18, 0.42, 0.20, 0.14);
                let d_cloud = c1.min(c2).min(c3).min(c4);

                let cloud_glow = (-(d_cloud.max(0.0) * 8.0)).exp() * 0.35 * bg_alpha;
                col = blend(col, [56.0, 189.0, 248.0], cloud_glow);

                let cloud_alpha = (1.0 - smoothstep(-aa, aa, d_cloud)) * bg_alpha;
                if cloud_alpha > 0.001 {
                    let ct = clamp((nx + 0.6) / 1.2, 0.0, 1.0);
                    col = blend(
                        col,
                        [
                            lerp(37.0, 56.0, ct),
                            lerp(99.0, 189.0, ct),
                            lerp(235.0, 248.0, ct),
                        ],
                        cloud_alpha,
                    );
                }

                let t1 = sd_triangle(nx, ny, 0.08, -0.34, -0.18, 0.08, 0.05, 0.08);
                let t2 = sd_triangle(nx, ny, -0.05, 0.02, 0.18, 0.02, -0.08, 0.46);
                let d_bolt = t1.min(t2);

                let cut_alpha = (1.0 - smoothstep(-aa, aa, d_bolt - 0.045)) * bg_alpha * 0.65;
                col = blend(col, [15.0, 23.0, 42.0], cut_alpha);

                let bolt_alpha = (1.0 - smoothstep(-aa, aa, d_bolt)) * bg_alpha;
                if bolt_alpha > 0.001 {
                    let bt = clamp((ny + 0.34) / 0.80, 0.0, 1.0);
                    col = blend(
                        col,
                        [
                            lerp(255.0, 251.0, bt),
                            lerp(255.0, 191.0, bt),
                            lerp(255.0, 36.0, bt),
                        ],
                        bolt_alpha,
                    );
                }

                let idx = (y * size + x) * 4;
                out[idx] = clamp(col[0], 0.0, 255.0) as u8;
                out[idx + 1] = clamp(col[1], 0.0, 255.0) as u8;
                out[idx + 2] = clamp(col[2], 0.0, 255.0) as u8;
                out[idx + 3] = clamp(col[3] * 255.0, 0.0, 255.0) as u8;
            }
        }
        out
    }

    fn build_dib_entry(size: usize) -> Vec<u8> {
        let rgba = render_rgba(size);
        let and_row_bytes = size.div_ceil(32) * 4;
        let and_size = and_row_bytes * size;
        let xor_size = size * size * 4;
        let mut dib = Vec::with_capacity(40 + xor_size + and_size);

        dib.extend_from_slice(&40u32.to_le_bytes());
        dib.extend_from_slice(&(size as i32).to_le_bytes());
        dib.extend_from_slice(&((size * 2) as i32).to_le_bytes());
        dib.extend_from_slice(&1u16.to_le_bytes());
        dib.extend_from_slice(&32u16.to_le_bytes());
        dib.extend_from_slice(&0u32.to_le_bytes());
        dib.extend_from_slice(&((xor_size + and_size) as u32).to_le_bytes());
        dib.extend_from_slice(&0i32.to_le_bytes());
        dib.extend_from_slice(&0i32.to_le_bytes());
        dib.extend_from_slice(&0u32.to_le_bytes());
        dib.extend_from_slice(&0u32.to_le_bytes());

        for y in (0..size).rev() {
            for x in 0..size {
                let idx = (y * size + x) * 4;
                dib.push(rgba[idx + 2]);
                dib.push(rgba[idx + 1]);
                dib.push(rgba[idx]);
                dib.push(rgba[idx + 3]);
            }
        }

        for y in (0..size).rev() {
            let mut row = vec![0u8; and_row_bytes];
            for x in 0..size {
                let alpha = rgba[(y * size + x) * 4 + 3];
                if alpha < 16 {
                    row[x / 8] |= 0x80 >> (x % 8);
                }
            }
            dib.extend_from_slice(&row);
        }

        dib
    }

    pub fn write_ico(path: &Path) {
        let sizes: &[usize] = &[16, 32, 48, 64, 128];
        let images: Vec<Vec<u8>> = sizes.iter().map(|&s| build_dib_entry(s)).collect();

        let mut ico = Vec::new();
        ico.extend_from_slice(&0u16.to_le_bytes());
        ico.extend_from_slice(&1u16.to_le_bytes());
        ico.extend_from_slice(&(sizes.len() as u16).to_le_bytes());

        let mut offset = 6u32 + (sizes.len() as u32) * 16u32;
        for (&s, img) in sizes.iter().zip(images.iter()) {
            let dim = if s >= 256 { 0u8 } else { s as u8 };
            ico.push(dim);
            ico.push(dim);
            ico.push(0);
            ico.push(0);
            ico.extend_from_slice(&1u16.to_le_bytes());
            ico.extend_from_slice(&32u16.to_le_bytes());
            ico.extend_from_slice(&(img.len() as u32).to_le_bytes());
            ico.extend_from_slice(&offset.to_le_bytes());
            offset += img.len() as u32;
        }

        for img in images {
            ico.extend_from_slice(&img);
        }

        let _ = fs::write(path, ico);
    }
}

fn main() {
    println!("cargo:rustc-check-cfg=cfg(has_bundled_backend)");
    println!("cargo:rerun-if-changed=assets/cloudrig.exe");
    println!("cargo:rerun-if-env-changed=CLOUDRIG_VERSION");

    let backend_path = PathBuf::from("assets").join("cloudrig.exe");
    if let Ok(meta) = fs::metadata(&backend_path) {
        if meta.len() > 1024 {
            println!("cargo:rustc-cfg=has_bundled_backend");
        }
    }

    let config = slint_build::CompilerConfiguration::new().with_style("fluent-dark".into());
    if let Err(err) = slint_build::compile_with_config("ui/app.slint", config) {
        panic!("Failed to compile Slint UI (ui/app.slint): {err}");
    }

    if let Ok(out_dir) = std::env::var("OUT_DIR") {
        let rgba_path = PathBuf::from(&out_dir).join("cloudrig_icon_64.rgba");
        let rgba = win_icon::render_rgba(64);
        let _ = fs::write(&rgba_path, rgba);
    }

    #[cfg(windows)]
    {
        let is_release = std::env::var("PROFILE").as_deref() == Ok("release");
        let cloudrig_version = std::env::var("CLOUDRIG_VERSION").ok();
        let cargo_pkg_version = std::env::var("CARGO_PKG_VERSION").unwrap_or_default();
        let resolved = match build_version::resolve_pe_version(
            cloudrig_version.as_deref(),
            &cargo_pkg_version,
            is_release,
        ) {
            Ok(resolved) => resolved,
            Err(err) => panic!("{err}"),
        };
        if let Some(warning) = resolved.warning {
            println!("cargo:warning={warning}");
        }

        if let Ok(out_dir) = std::env::var("OUT_DIR") {
            let ico_path = PathBuf::from(out_dir).join("cloudrig.ico");
            win_icon::write_ico(&ico_path);
            let mut res = winresource::WindowsResource::new();
            if let Some(p) = ico_path.to_str() {
                res.set_icon(p);
            }
            res.set_version_info(
                winresource::VersionInfo::FILEVERSION,
                resolved.version.numeric,
            );
            res.set_version_info(
                winresource::VersionInfo::PRODUCTVERSION,
                resolved.version.numeric,
            );
            res.set("FileVersion", &resolved.version.display);
            res.set("ProductVersion", &resolved.version.display);
            res.set("ProductName", "CloudRig");
            res.set(
                "FileDescription",
                "CloudRig — Native Windows GCP & AWS Spot Cloud Gaming (Slint)",
            );
            res.set_manifest(build_version::WINDOWS_MANIFEST);
            if let Err(e) = res.compile() {
                if is_release {
                    panic!("winresource resource compilation failed in release build: {e}");
                }
                println!("cargo:warning=winresource resource embed skipped: {e}");
            }
        }
    }
}
