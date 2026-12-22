# Resguardo: notas para trabajar en este repositorio

App de respaldos para músicos (Go + interfaz HTML embebida en `ui/`). La interfaz y los mensajes están en español rioplatense.

## Compilar en el entorno de Claude

`go.mod` fija Go 1.26.12 y las dependencias están en `go.sum`: alcanza con `GOTOOLCHAIN=go1.26.12 go test ./... && ./build.sh` (el proxy de Go responde desde el 22/12/2026; ya no hacen falta `go.local.mod` ni espejos). Antes de publicar: `GOOS=windows govulncheck .` y `GOOS=darwin govulncheck .` sin fallas; si las hay, subir Go o la librería. Go 1.26 pide macOS 12 (Go 1.27 pediría 13).

El instalador de Windows sale de `installer/resguardo.nsi` con NSIS (`apt-get install nsis`; `build.sh` lo arma si encuentra `makensis`). Es de 64 bits e instala por usuario en `%LOCALAPPDATA%\Programs\Resguardo`, para que la actualización automática pueda reemplazar el .exe. Se puede probar con Wine 64 bits (`/usr/lib/wine/wine64`, con Xvfb y xdotool para tocar botones). Wine se cae con "free(): invalid pointer" si hereda el entorno completo de la sesión de Claude: hay que arrancarlo con entorno limpio, por ejemplo `env -i HOME=/root PATH=/usr/bin:/bin DISPLAY=:99 WINEPREFIX=... WINEDEBUG=-all /usr/lib/wine/wine64 ...`.

`rsrc_windows_amd64.syso` (ícono, manifiesto y versión del .exe) sale de `winres/winres.json` con go-winres; al cambiar de versión hay que regenerarlo.

## Publicar una versión nueva (la app se actualiza sola)

1. Subir `AppVersion` en `model.go`, las versiones de `winres/winres.json` (y regenerar el .syso) y la primera línea de `LEEME.txt`, y sumar la versión a `HISTORIA` en `ui/app.js` (pantalla "Acerca de").
2. `go test ./... && ./build.sh`
3. Escribir las novedades (una por línea, en lenguaje de usuario) en un archivo de texto.
4. `go run ./tools/publicar -clave <archivo con la clave> -notas <novedades.txt>`
   Copia los zips y el instalador a `descargas/` (con la versión en el nombre y con nombre fijo para el README), borra los de versiones anteriores y escribe `version.json` firmado. Las actualizaciones usan el zip; el instalador es para instalar la primera vez.
5. Commit y push a `main`.

Reglas:
- La clave privada de firma (Ed25519) NUNCA va al repositorio. Está en el documento `claude/resguardo.md` del proyecto "Nerd" de Joaquín. La pública está en `update.go`.
- Nunca volver a publicar una versión con el mismo número y otros archivos: siempre un número nuevo.
- La app consulta `https://raw.githubusercontent.com/joaquinnachman/resguardo/main/version.json` al abrirse, al abrir la ventana (si la última búsqueda tiene más de 10 min) y cada hora. La instala cuando no hay respaldos en curso ni un DAW abierto, y si la versión nueva no arranca en 45 s vuelve sola a la anterior.
- Probar actualizaciones sin publicar: variable de entorno `RESGUARDO_ACTUALIZACIONES` con otra dirección de `version.json` (igual se exige la firma).
- Importar de Cobian (`importar.go`): formato de Cobian 11 confirmado con la lista real de Joaquín (prueba `TestImportCobian11Real`, con nombres cambiados): filtros 1 = carpeta y 3 = máscara; "Create separated backups=false" con un origen y "Always create top directory=false" = lo de adentro del origen directo en el destino (modo directo + `contentsOnly`). Falta ver: `cbSettings.ini` (opciones generales), eventos, FTP y el orden de los días cuando no son los 7.
- La interfaz no puede tener scripts en línea (CSP `script-src 'self'` en `securityHeaders`).
- Al mandarle archivos a Joaquín por el chat, los `.exe` van dentro de un `.zip` (el chat no deja bajar `.exe`), y él no puede subir `.lst` de Cobian tal cual (UTF-16): pedírselos en `.zip` o guardados como UTF-8.

## Hecho en 1.3.0

Un solo tipo de copia ("Copia de carpetas", `completo` + `Direct`, compara fecha y tamaño; `simplifyTask` migra completo/incremental/diferencial al cargar, al guardar y al importar). Puntos de restauración opcionales (`restorePoints`, `_Resguardo versiones/<AAAA-MM-DD HH.MM.SS>`, últimos 5, también para lo que quita el espejo). Vista previa al ejecutar a mano (`PreviewTask` en `preview.go`, ruta `preview`). Logo A (se genera con rsvg-convert + PIL; `ui/icono-claro.png` para la apariencia clara). Cobian sólo aparece en Importar desde Cobian. La apariencia se elige en Opciones → General → Tema.

## Hecho en 1.3.1

Caché de íconos de Windows refrescada al arrancar cada versión nueva (`refreshShellIcons`, falta confirmar en el Windows de Joaquín que la barra de tareas cambie). Disco entero como origen = "sólo lo de adentro" (`sourceIsDriveRoot`). Nunca se leen ni copian `$RECYCLE.BIN`/`RECYCLER`/`RECYCLED`/`System Volume Information` (`isNeverCopyDir`) ni `pagefile.sys`/`hiberfil.sys`/`swapfile.sys`/`DumpStack.log(.tmp)` (`isNeverCopyFile`), en ningún nivel; otras cosas de sistema sólo en la raíz de un disco (`isSystemRootItem`).

## Hecho en 1.3.2

Filtros: "Buscar…" agrega la carpeta directo (`filterList`, `lastFilterKind`). Doble aviso antes de cualquier borrado (`confirmSheet(..., sure)`; todo borrado nuevo tiene que pasar `sure`). "Al conectar el disco" (`drives.go`: `driveWatcher` cada 5 s, sólo en la transición desconectado → conectado, nunca al arrancar; preguntar / comparar / copiar; horas mínimas; `Status.Asks` + ruta `asks/done`; `engine.OnAsk` abre la ventana). Probado bajo Wine: al aparecer K: la tarea "copiar" copió y la de "preguntar" dejó la pregunta. La protección "otro disco en la misma letra" (número de serie de volumen, `TaskState.Volumes`) no se puede probar con Wine (da el mismo número para todo): falta confirmarla con discos USB reales.

## Hecho en 1.3.3

Arreglo de la actualización automática (`removeOldDownloads()` al arrancar, antes de bajar nada; `maybeInstall` vuelve a bajar si el zip ya no está). "Sincronizar en los dos sentidos" (`sync.go`, campo `twoWay`): un origen y un destino locales, sin compresión ni cifrado; foto de los dos lados en `TaskState.Sync`; lo del origen se sube solo, lo del destino / conflictos / borrados quedan en `TaskState.SyncPending` y se preguntan (aviso `sincronizar` que abre la ventana sólo si cambió lo pendiente, `SyncAsked`); la primera vez no copia nada solo; puntos de restauración siempre (lo del origen va a `<fecha>/Origen/`); rutas `sync/pending` y `sync/apply` (trabajo de la cola, `applySync`; si un archivo cambió mientras se revisaba, no se toca). Por defecto: preguntar siempre; en conflictos la opción sugerida es "quedarme con los dos". Probado con `TestTwoWaySync`, con Playwright y bajo Wine (E:\ ↔ G:\Mi unidad\BK). "Acerca de" acortado (sólo las novedades de la versión instalada; `HISTORIA` se sigue completando).

Entorno: desde el cambio de contenedor del 14/12, `golang.org/x` se baja directo (no hace falta clonar); `go.local.mod` = copia de `go.mod`. `tray_windows.go` necesita `systray.SetOnTapped` (fyne systray ≥ 1.12; antes se compilaba con una copia de master). go-winres: `GOBIN=/home/claude/tools go install github.com/tc-hib/go-winres@latest`. La clave de firma va en `/home/claude/claves/resguardo-firma.key` (sacarla del documento del proyecto, nunca al repo).

## Hecho en 1.3.4

Arreglo del espejo (tarea F:\ → H:\ de Joaquín: la vista previa marcaba miles de Thumbs.db/.DS_Store y carpetas `$RECYCLE.BIN` copiadas por Cobian como "para quitar"): el espejo y la vista previa no tocan en el destino lo que los filtros de la tarea o las reglas fijas (`isNeverCopyFile`/`isNeverCopyDir`) excluyen (`mirrorFilteredOut`, con `rc.filter`, `rc.srcRoot`, `rc.topReal`). Prueba `TestMirrorKeepsFilteredOut`; probado bajo Wine con F: y H: simulados.

## Hecho en 1.3.5

1. Listas enteras (pedido de Joaquín: "por más engorroso que sea", quiere ver TODOS los archivos que se van a copiar, modificar o quitar): la vista previa ya no corta en 300 (`previewMaxItems` = 500000, sólo como tope de seguridad) y la revisión de la sincronización tampoco. `longList()` en ui/app.js dibuja de a tandas de 400 para no trabar la ventana, muestra las rutas enteras (sin "…"), tiene buscador y "Guardar la lista (.txt)". Probado con Playwright con 7000 archivos (se dibujan todos en ~6 s, el buscador filtra y el .txt tiene las 7000 líneas). Hecho, sin publicar.
2. Disco que todavía no está (le pasó a Joaquín en la notebook: la tarea "BK PROYECTOS MOTEL" corrió "al iniciar" antes de que Google Drive para escritorio montara G: y falló con "mkdir G:\Mi unidad: El sistema no puede encontrar la ruta"). Ahora, antes de correr, `missingDrives` revisa los discos de los orígenes y destinos locales; si falta alguno no es un error: `waitForDrives` anota la tarea (aviso en el registro) y `checkWaiting` (cada 5 s, en `driveWatcher`) la pone en la cola apenas aparece ("apareció el disco"). Nunca se crea la carpeta de un disco que falta. Prueba `TestWaitsForMissingDrive`. Hecho, sin publicar.
3. Sincronización más intuitiva (Joaquín: "cada vez que cambio un .cpr me pregunta si quiero traer el .cpr viejo desde el Drive"). En `runSync`: (a) si los dos lados tienen el mismo tamaño y el mismo contenido (`sameContent`, sólo archivos ≤ 64 MB para no bajar de la nube), ya está sincronizado; (b) si el destino cambió pero quedó con una versión más vieja que la del origen y no posterior a la última sincronización (`staleDest`), se vuelve a subir la del origen sin preguntar; (c) auto-guardados y copias de los DAW (`dawAutoFile`: .bak, .csh, .peak, .asd, "Auto Saves", Backup de Ableton, Session File Backups) borrados del origen se quitan del destino sin preguntar (quedan en los puntos de restauración). En la revisión, cada archivo muestra fecha y tamaño de los dos lados con la marca "más nuevo", y si el origen es más nuevo la opción sugerida es dejar el del origen. Prueba `TestTwoWaySyncSmarter`. Hecho, sin publicar.
Probado bajo Wine: con Q: ausente la tarea quedó esperando y corrió sola al aparecer. (Quedó publicada con dos entradas "1.3.5" en `HISTORIA` —una de otra sesión que la había preparado—; "Acerca de" muestra la más corta. Ya corregido en el repo para la próxima.)

## Hecho en 1.3.6

Revisión completa del 22/12/2026 (pruebas en `safety_test.go`, las cinco primeras fallan con la 1.3.5):

1. `pruneRestorePoints` borraba cualquier carpeta de `_Resguardo versiones`, también las de Proyectos de DAW: ahora sólo las que son una fecha (`parseSnap`).
2. El espejo podía sacar `_Resguardo versiones` / `_Espejo seguro` del destino si el origen tenía las suyas: `isReservedTop` (ni se copian ni se tocan en la raíz).
3. Si no se puede guardar la versión anterior, NO se pisa ni se borra el archivo (`keepRestorePoint` devuelve error y `undo`; `keepOriginPoint` devuelve error). Si falla la copia, la anterior vuelve a su lugar.
4. Regresión de la 1.3.5: con un destino desconectado no se copiaba a ninguno. Ahora `canRunNow` / `missingRoot`: copia a los que están y completa el otro cuando aparece.
5. Sincronización: un lado vacío de golpe, el destino que desapareció o una carpeta que no se pudo leer (`ScanOptions.Unreadable`, `underAny`) no cuentan como borrado. Cancelar no pierde la foto; si el destino cambió mientras se subía, no se pisa.
6. Mayúsculas: en Windows y Mac se compara sin distinguirlas (`foldRel`, `relKey`, `matchCase`).
7. Go 1.24.7 → 1.26.12 y librerías al día: govulncheck pasó de 50 fallas a 0.
8. Interfaz: Pausar y Cancelar sólo cuando hay algo corriendo; la lista de tareas al pie de la columna; el estado de abajo dice si hay cambios para revisar o un disco que falta; Sumar / Espejo / En los dos sentidos como una sola elección en General (`copyModes`; se sacó Espejo de Avanzado); origen en el encabezado; Más… → abrir destino / versiones guardadas (`task/open`); listas largas de a tandas al bajar (probado con 60.000); Privacidad y términos en Acerca de.

Actualización automática 1.3.5 → 1.3.6 probada bajo Wine antes de publicar, con un `version.json` firmado que apunta a un servidor local (`RESGUARDO_ACTUALIZACIONES=http://127.0.0.1:8099/version.json`): instaló sola y conservó las tareas. Conviene repetirlo en cada versión.

## Pendiente para la próxima versión (no publicar hasta que Joaquín lo pida)

Hecho el 22/12/2026, sin publicar (`guard.go`, pruebas en `guard_test.go`; probado con Playwright y bajo Wine con un disco chico):

1. Freno ante cambios raros (`changeGuard`, `changeGuardFiles` = 1000; Opciones → Avanzado): si en un destino hay que quitar o reemplazar 1000 archivos o más, o el 30 % de lo que hay (desde 50), no se toca nada y se pregunta (aviso `frenada`, abre la ventana; no repite antes de 12 h salvo corrida manual). También en la sincronización (reemplazos y borrados que hace sola). Sigue sólo con `approved` en la ruta `run`, que la ventana manda después de mostrar la vista previa y, si es un cambio raro, el doble aviso. "Ejecutar todas" no aprueba. Lo nuevo no cuenta. No cubre: destinos FTP/SFTP, copias con fecha o comprimidas (no pisan nada) ni Proyectos de DAW (guardan versiones).
2. Espacio libre (`checkSpace`, `fitItems`): si no entra todo, avisa (aviso `espacio`), copia primero lo más nuevo y el espejo no quita nada esa vez. Deja 100 MB libres. Las copias con fecha y cada proyecto de DAW se hacen enteros o no se hacen (`spaceForAll`). En unidades de nube (`isCloudPath`) sólo avisa, porque el espacio que informan no es confiable. No cubre FTP/SFTP ni ZIP/7z.

La vista previa y la copia usan la misma comparación (`planDest`); una carpeta de primer nivel que se quita ahora cuenta y lista todos sus archivos. Los avisos quedan en `TaskState.Alerts`. Falta sumar a `HISTORIA` al publicar.

Ideas sin pedir: cifrar las contraseñas guardadas (FTP, correo, cifrado; en Windows, DPAPI).
