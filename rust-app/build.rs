fn main() {
    #[cfg(target_os = "windows")]
    {
        let mut res = winresource::WindowsResource::new();
        res.set_icon("assets/app.ico");
        res.set("ProductName", "Asisten Mandarin");
        res.set("FileDescription", "Asisten Belajar Mandarin Overlay");
        res.compile().expect("failed to compile Windows icon resource");
    }
}
