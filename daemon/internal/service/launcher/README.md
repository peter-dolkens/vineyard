scripts/build-daemon.sh builds `vineyardd-launcher.exe` (cmd/vineyardd-launcher) into this folder
before each Windows build of vineyardd and removes it afterwards, so the daemon embeds a launcher
for its own architecture. A Windows build without it still works; its logon task then runs
vineyardd.exe directly and shows a console window.
