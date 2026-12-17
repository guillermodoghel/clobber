# El ciclo de vida del journal: del comando al archivo, del archivo al bucket

Que es "el archivo" de Clobber, que contiene byte a byte, como se escribe, que pasa cuando el
proceso muere o se deploya, y como viaja a S3 y vuelve. Escrito 2026-08-26 a partir del codigo
tal como esta (`journal/`, `journal/ship/`, `engine/snapshot.go`, `gateway/cell.go`,
`cmd/clobberd/main.go`); las decisiones que lo explican estan en DECISIONS.md y se citan por
titulo. Cuando este texto y el codigo difieran, gana el codigo, y este archivo se corrige.

Snippet interactivo (bytes anotados, diagramas): ver `docs/SNIPPETS.md`, fila 2026-08-26.

## 1. Que hay en el disco

Una celda es un directorio, el que recibe `-journal`. En sandbox-1 es `/data/clobber/journal`,
sobre el volumen de datos (25 GiB gp3, cifrado, `DeleteOnTermination=no`: sobrevive a la
instancia, ver `deploy/INVENTORY.md`).

```
/data/clobber/journal/
  00000000000000000001.jrnl      segmento cerrado: inmutable, ya en el bucket
  00000000000010693089.jrnl      segmento activo: el unico que recibe appends
  snapshots/
    00000000000010932176.snap    estado completo a esa secuencia (formato 13)
    00000000000010693088.snap.tmp  un snapshot que murio a mitad: nunca se lee, se borra
  sealed-bv2/                    segmentos de la behaviour version 2, sellados en el upgrade
    00000000000000000001.jrnl    legibles solo por el binario que los escribio
```

Los nombres son la primera secuencia que contiene el archivo, con 20 digitos, asi que el orden
lexicografico es el orden del log. `segments()` ignora subdirectorios: `snapshots/` y
`sealed-bv*/` no se confunden con el log.

Tres tipos de archivo, tres roles:

| Archivo | Que es | Quien lo escribe | Quien lo lee |
| --- | --- | --- | --- |
| `NNN.jrnl` | Comandos, en orden total, con checksum | `journal.Append` (la gateway) | replay en el arranque, el projector (`Tail`), el shipper, el tape |
| `snapshots/NNN.snap` | El estado del engine a la secuencia NNN | `Cell.Snapshot` (cadencia y shutdown) | `recoverState` en el arranque, el shipper |
| `sealed-bvN/` | El log de una behaviour version anterior | `journal.SealSegments` en un upgrade | nadie en produccion; forense |

## 2. El segmento por dentro

Un segmento es un header de 21 bytes seguido de registros. El formato es explicito, campo por
campo, sin reflection (DECISIONS "The journal format is explicit, not reflected"). Los
primitivos viven en `internal/wire`: uvarint para enteros sin signo, varint zigzag para los
con signo (los negativos de rebates y shorts pesan un byte), strings con prefijo de longitud,
bools de un byte, maps con las claves ordenadas.

### Header (21 bytes, offsets fijos)

| Offset | Bytes | Campo | Hoy |
| --- | --- | --- | --- |
| 0 | 8 | magic `CLBRJRNL` | un archivo equivocado falla en el primer byte |
| 8 | 1 | format version | 4 (piso legible: 2) |
| 9 | 4 | engine behaviour version, uint32 LE | 10 |
| 13 | 8 | primera secuencia del segmento, uint64 LE | |

Las dos versiones responden preguntas distintas y se mueven por separado: el formato dice como
estan puestos los bytes; la behaviour version dice que hace el engine con ellos. Un segmento
declara exactamente un formato: si `Open` encuentra una cola escrita por un build anterior, la
sella rotando antes del primer append nuevo, y ningun archivo mezcla formatos.

### Registro (frame de 8 bytes mas payload)

| Bytes | Campo |
| --- | --- |
| 4 | longitud del payload, uint32 LE (mas de 64 MiB es corrupcion, no se cree) |
| 4 | CRC32C (Castagnoli) del payload, uint32 LE |
| n | payload: el comando codificado |

### Payload: el comando

Cabecera comun, luego el cuerpo del kind:

```
seq            uvarint     asignada por el journal en Append
tenant         string      primer campo de toda clave en el sistema
issued_at      varint      milisegundos, estampado por la gateway ANTES de journalear
id             string      el id publico del objeto (ord_..., acc_..., mkt_...)
idem_key       string      vacio cuesta un byte
request_hash   string(32)  presente solo si idem_key no es vacio
kind           uvarint     los numeros de kind no se reusan jamas
body           ...         campos del kind, en orden fijo; se agregan al final, nunca se reordenan
```

Un decoder que encuentra un kind desconocido se niega a adivinar. Un registro que pasa el
checksum y no decodifica es un error, no una cola rota: significa que el formato cambio debajo
nuestro y adivinar corromperia estado en silencio.

### Un segmento real, byte a byte

Generado con `journal.Open` sobre un directorio vacio y dos `Append`: un `create_account` y un
`place_order` con idempotency key. 233 bytes.

```
00000000  43 4c 42 52 4a 52 4e 4c  04 0a 00 00 00 01 00 00  |CLBRJRNL........|
00000010  00 00 00 00 00 3a 00 00  00 97 4d 70 bd 01 08 65  |.....:....Mp...e|
00000020  6e 76 5f 64 65 6d 6f 80  a0 e5 ba 9c 66 10 61 63  |nv_demo.....f.ac|
00000030  63 5f 37 48 71 32 6b 4c  39 6d 58 77 33 70 00 03  |c_7Hq2kL9mXw3p..|
00000040  10 61 63 63 5f 37 48 71  32 6b 4c 39 6d 58 77 33  |.acc_7Hq2kL9mXw3|
00000050  70 05 61 6c 69 63 65 8a  00 00 00 fb 8a 0d e3 02  |p.alice.........|
00000060  08 65 6e 76 5f 64 65 6d  6f d0 af e5 ba 9c 66 10  |.env_demo.....f.|
00000070  6f 72 64 5f 34 6b 51 39  6e 50 32 72 58 76 37 7a  |ord_4kQ9nP2rXv7z|
00000080  07 69 64 65 6d 2d 61 31  20 00 00 00 00 00 00 00  |.idem-a1 .......|
00000090  00 00 00 00 00 00 00 00  00 00 00 00 00 00 00 00  |................|
000000a0  00 00 00 00 00 00 00 00  00 05 10 6f 72 64 5f 34  |...........ord_4|
000000b0  6b 51 39 6e 50 32 72 58  76 37 7a 10 61 63 63 5f  |kQ9nP2rXv7z.acc_|
000000c0  37 48 71 32 6b 4c 39 6d  58 77 33 70 10 6d 6b 74  |7Hq2kL9mXw3p.mkt|
000000d0  5f 38 4b 64 32 6e 51 72  35 76 58 77 39 01 01 7a  |_8Kd2nQr5vXw9..z|
000000e0  c8 01 01 00 00 00 00 00  00                       |.........|
```

Leido:

- `0x00` header: magic, formato `04`, behaviour `0a 00 00 00` (10), primera seq `01`.
- `0x15` registro 1: longitud `3a` (58), CRC `97 4d 70 bd`. Payload: seq `01`, tenant
  `08 "env_demo"`, issued_at `80 a0 e5 ba 9c 66` (zigzag de 1756166400000), id
  `10 "acc_7Hq2kL9mXw3p"`, idem_key `00` (vacio, sin hash), kind `03` (create_account),
  cuerpo: account, reference `05 "alice"`.
- `0x57` registro 2: longitud `8a` (138), CRC `fb 8a 0d e3`. Payload: seq `02`, tenant,
  issued_at, id `ord_4kQ9nP2rXv7z`, idem_key `07 "idem-a1"`, request_hash `20` mas 32 bytes,
  kind `05` (place_order), cuerpo: order, account, market, side `01` (buy), type `01` (limit),
  price `7a` (zigzag de 61), qty `c8 01` (zigzag de 100), tif `01` (gtc), post_only,
  reduce_only, stp, client_order_id, expires_at, max_slippage_bps, todos cero.

Los precios y cantidades son los enteros escalados del engine (61 = "0.61" en un mercado con
tick 0.01). La conversion decimal ocurre en la gateway, una vez, en el borde: el archivo nunca
ve un decimal.

## 3. El camino de escritura: de un request a un byte durable

Todo comando pasa por `Journal.AppendFunc` (`journal/journal.go`), que es donde se decide el
orden de todo el sistema:

1. **Bajo `mu`** (el lock de append): si el segmento activo pasa de 64 MiB, rota. `seq++`,
   se estampa en el comando, se codifica el payload, se escribe frame y payload en un
   `bufio.Writer` de 1 MiB. Todavia no hay nada en el disco.
2. **El hook, todavia bajo `mu`**: la celda encola el comando estampado en el canal del engine.
   Como pasa antes de soltar el lock, dos writers observan sus hooks en el orden que sus
   registros tienen en el log: **orden de journal = orden de engine**, sin un segundo mecanismo
   que mantener consistente (DECISIONS "Journal order is engine order"). Si el canal esta lleno
   (1024), el enqueue bloquea bajo el lock: backpressure del engine aplicada en el unico punto
   donde el orden ya esta fijo.
3. **Suelta `mu`, entra a `syncTo(seq)`**: toma `syncMu`. Si `synced >= seq`, el fsync de otro
   ya cubrio este comando y vuelve sin tocar el disco. Si no, flush del buffer y `fsync`, y
   `synced` avanza hasta la ultima seq escrita. Es group commit sin timer ni goroutine: el batch
   es lo que llego mientras el fsync anterior estaba en vuelo (DECISIONS "Group commit with no
   timer and no goroutine"). El milisegundo del ack es el fsync; matching es microsegundos,
   encode 92 ns.
4. **El ack** vuelve al cliente solo cuando el fsync termino **y** el engine aplico el comando,
   por eso la respuesta ya trae los fills de entrada. Si el fsync falla despues del enqueue, la
   celda deja de aceptar trabajo (`Cell.fail`): el estado en memoria puede estar adelante del
   log, que es exactamente la situacion de un standby, y la respuesta honesta es la misma,
   dejar de acknowledgear y que un restart replaye.

La rotacion (`rotateLocked`) hace flush, fsync y close del segmento viejo, crea el nuevo con
`O_EXCL`, escribe el header y lo fsyncea. Un segmento cerrado no se toca nunca mas: es la unidad
que viaja al bucket.

## 4. El snapshot: una posicion, no un log

`Cell.Snapshot` (`gateway/cell.go`) escribe el estado completo del engine a la secuencia
aplicada, en `<journal>/snapshots/%020d.snap`. El engine solo serializa (es su unica funcion
aqui, y sigue sin hacer IO): streamea chunks de ~1 MiB por un pipe acotado de 64 slots hacia
una goroutine que escribe el archivo. Ninguna punta tiene el snapshot entero en memoria desde el
formato 13 (DECISIONS "El snapshot fluye", el cierre de KNOWN-ISSUES 15: el sandbox se quedaba
sin memoria con tres copias de ~200 MB).

**Formato** (`engine/snapshot.go`, version 13, piso restaurable 9):

```
header   "CLBRSNAP" (8) + version (1) + behaviour version uint32 LE (4)     13 bytes, offsets fijos
body     seq                              la secuencia del journal que refleja
         tenants, ordenados por id        por tenant: seq, limites, cuentas, ordenes,
                                          cola de retiro (en SU orden: es estado), mercados
                                          (el book como los ids resting en orden de book),
                                          API keys, registros de idempotencia (en orden de
                                          grabacion), monedas, webhooks
         ledger                           claves en orden estable: tenant, cuenta, activo, total, held
trailer  hash del ledger (32)             lo que el ledger hasheaba al escribirse
         CRC32C (4)                       sobre body + hash
```

Dos chequeos independientes porque atrapan cosas distintas: el checksum dice que los bytes son
los que se escribieron (disco malo, copia truncada); el hash del ledger dice que el estado que
salio del decoder es el que entro al encoder (un bug de codec produce un archivo intacto que
decodifica a otra plata). Todo se escribe ordenado por id, porque un snapshot que dependa del
orden de iteracion de un map hashearia distinto cada vez. La propiedad que se testea: restaurar
y volver a snapshotear produce bytes identicos.

**Durabilidad del archivo**: `journal.WriteSnapshot` escribe `NNN.snap.tmp`, fsync, rename a
`NNN.snap`, fsync del directorio. Un crash a mitad deja un `.tmp` que ningun listado considera
(el sufijo no es `.snap`) y que se borra cuando convenga; el de `00000000000010693088.snap.tmp`
(413 MB) en sandbox-1 es uno de esos.

**Cadencia** (`StartSnapshotter`, DECISIONS 2026-08-04): cada 10M comandos o cada hora, lo que
llegue primero, chequeado cada minuto, y solo si llegaron comandos desde el ultimo; una celda
idle no escribe nada. Mas el **snapshot de shutdown** en `Close`, que siempre cubre el journal
entero y es lo que convierte un upgrade de behaviour en un restart. Tamano en sandbox-1: ~437
a 459 MB a la seq 10.9M (la mayor parte son los registros de idempotencia de las 24 h de
ventana); 100K ordenes resting pesan 5.7 MiB, 73 ms escribir, 84 ms restaurar.

## 5. El arranque: de que se para la celda

`recoverState` (`gateway/cell.go`) es la decision, y `NewCell` la ejecuta:

1. `journal.LatestSnapshot`: el `.snap` de nombre mas alto. Si existe, `engine.RestoreState`
   lo lee streameado, verificando checksum y hash del ledger; `snapSeq` es la posicion.
2. Si hay snapshot y **ningun** segmento, es un punto de restore completo (un restore desde el
   bucket cuyo snapshot cubria todo lo shippeado tiene exactamente esa forma): `OpenAt(dir,
   snapSeq)` arranca el segmento nuevo en `snapSeq+1`. Un log que arrancara en 1 debajo de un
   estado en N tendria sus registros nuevos silenciosamente salteados por el filtro `from` del
   proximo replay.
3. Si no, `journal.Open(dir)`: lista segmentos, escanea el **ultimo** (solo ese puede tener cola
   rota: los anteriores estaban completos cuando se creo el siguiente). Header: magic, formato
   en rango, behaviour igual a la del build. Registros: un frame corto, una longitud imposible,
   un payload corto o un CRC que no cierra terminan el escaneo, y el archivo se **trunca** ahi.
   Ese es el proceso muerto a mitad de escritura, y el registro anterior es el ultimo comando
   que se acknowledgeo: exactamente el punto de recuperacion que la promesa de durabilidad
   implica (DECISIONS "Recovery: torn tails are truncated, everything else is fatal"). Si la
   cola escanea a cero (crash entre rotar y el primer append), la seq es `first-1`, nunca cero.
4. `Replay(snapSeq)` aplica todo lo que vino despues del snapshot, saltando los segmentos que
   quedan enteros por debajo. Una seq que salta (`5 -> 7`) es un agujero y el replay **se
   niega**: entregar lo de los dos lados y reportar exito traeria la celda con las ordenes de
   alguien faltando y sin queja. Un registro intacto que no decodifica, lo mismo. Las
   rejections replayeadas son rejections: no cambiaron nada entonces y no cambian nada ahora.
5. La vista de autenticacion se reconstruye del estado (`EachAPIKey`), porque el snapshot se
   salto los comandos que la alimentan; el replay de la cola la alimenta despues por el camino
   normal. `applied = journal.LastSeq()`, arranca la goroutine del engine, se sirve.

Numeros: el replay corre a ~693K comandos/s en flujo de matching real, asi que 10M comandos
son 15 a 26 segundos segun la maquina; el snapshot de shutdown de 213 MB restauro streameado
con cero swap en la caja de 1 GiB.

### Cuando el engine crashea (OOM, SIGKILL, panic, corte de luz)

Nada especial: es el camino de arriba con una cola rota. systemd (`Restart=always`) relanza,
`Open` trunca la cola, el replay corre desde el snapshot mas nuevo, y el proceso sirve en
segundos. En sandbox-1 paso el 2026-08-25 a las 11:49 UTC (OOM global) y dos veces el 23:
vuelta en ~10 s, ningun comando perdido, porque **SIGKILL es el camino para el que el journal
fue disenado**. Lo que se pierde en un crash es el snapshot de shutdown (no hubo `Close`), o
sea que el proximo arranque replayea mas cola: costo en segundos, no en datos.

Los datos que un crash SI puede perder son los que nunca fueron durables: un comando encolado
al engine cuyo fsync no termino. Ese comando tampoco fue acknowledgeado, asi que el cliente
tiene un timeout, no un exito fantasma; con idempotency key, reintenta y obtiene la respuesta
correcta.

### Cuando se deploya

`systemctl stop clobberd` manda SIGTERM. La celda deja de admitir, drena lo en vuelo (hasta 10
s), y `Close`: espera los in-flight, escribe el **snapshot de shutdown** (solo si el journal
avanzo desde el ultimo), cierra el canal, espera al engine, flush y fsync del journal. Recien
entonces el shipper hace su ultimo `Tick`, para que la epoch del bucket termine sobre ese
snapshot. `TimeoutStopSec=300` en la unit porque el snapshot de 450 MB tarda 80 a 125 s en esa
caja; a 120 s el stop fue SIGKILLeado tres veces el 2026-08-26 (KNOWN-ISSUES 16): seguro por
construccion, pero sin snapshot de shutdown, que para un bump de behaviour es una precondicion
fallida.

Mismo behaviour version: arranca el binario nuevo, encuentra snapshot mas cola vacia, sirve.
Segundos.

**Bump de behaviour version** (`engine.BehaviourVersion`, DECISIONS "The engine's behaviour
gets a version"): el binario nuevo llama `Open`, que rechaza los segmentos con
`ErrBehaviourMismatch`. `recoverState` entonces pregunta lo unico que puede preguntar a traves
de versiones, donde termina el log (`LastSeqAnyBehaviour`: decodificar no depende de la
behaviour, solo el significado). Si el snapshot cubre todo (`snapSeq >= lastSeq`), sella los
segmentos en `sealed-bv<N>/` y continua con `OpenAt(snapSeq)` bajo la version nueva. Si no,
**se niega** con el remedio en el mensaje: correr el binario anterior una vez para que su
shutdown snapshot los cubra. La asimetria es deliberada: un snapshot es una posicion y cruza
versiones; un log es un conjunto de preguntas y solo el engine que las contesto las contesta
igual. Una version vieja se rechaza tan firme como una nueva: el engine "mejor" produciendo
respuestas distintas a preguntas ya contestadas es precisamente la falla que se evita.

## 6. El viaje al bucket

`journal/ship` (DECISIONS "The journal ships, and a cell comes back from the bucket",
2026-08-16) corre dentro de clobberd cuando hay `-ship-bucket`. En sandbox-1:
`s3://clobber-cells-us-east-1/cells/sandbox-1/` (prefijo por defecto `cells/<cell-id>`). El
driver S3 es propio (SigV4 a mano, sin SDK); la cadena de credenciales es env, archivo
compartido, IMDSv2.

### La epoch

Al arrancar, el shipper reclama la siguiente epoch con un CAS sobre `<prefix>/lease`, un JSON
`{epoch, holder, behaviour_version, claimed_at}` escrito con `If-Match` sobre el ETag leido
(o `If-None-Match` si no existe). Fallar en reclamar es **fatal al arranque**, a proposito: una
celda que debe shippear y no alcanza su bucket tiene la durabilidad apagada en silencio, y eso
debe fallar ruidoso antes que operar sin ella. Cada arranque es una epoch nueva (sandbox-1 iba
por la 21 el 2026-08-26).

Una epoch es autocontenida: arranca shippeando el snapshot mas nuevo que el reclamante tiene,
y los segmentos enteros por debajo de ese snapshot nunca se suben. Restore lee exactamente una
epoch y jamas cose entre dos. Esa es la propiedad de fencing (las subidas tardias de un
reclamante muerto caen en una epoch muerta) y la propiedad de restore, en una.

```
cells/sandbox-1/
  lease                                          {"epoch":21,"holder":"ip-.../sandbox-1 pid 1234","behaviour_version":10,...}
  e0000000021/
    snapshots/00000000000010932176.snap          como se escribio
    segments/00000000000010693089.jrnl           segmentos cerrados, enteros, inmutables
    chunks/00000000000010999001.jrnl/
      00000000000000000000                       el segmento activo, en deltas por offset
      00000000000000020480                       cortadas en el ultimo registro completo
      ...
```

### El tick (cada 5 segundos, y uno inmediato al arrancar, y uno final al drenar)

1. **Snapshots**: sube cada `.snap` local que la epoch no tiene, del mas viejo al mas nuevo.
   En el primer pase fija `baseSnapSeq`, el piso de la epoch.
2. **Segmentos cerrados**: sube enteros los que no estan subidos y no quedan cubiertos por el
   snapshot base. La rotacion se nota como un cambio de nombre del activo; el predecesor sube
   entero y sus chunks quedan superados.
3. **El activo**: `journal.SafeLen` mide exactamente cuantos bytes son header mas registros
   completos (el prefijo de longitud y el CRC hacen el corte exacto); si hay bytes nuevos, sube
   el delta desde el ultimo offset como `chunks/<segmento>/<offset>`. Un registro a medio
   escribir no se cuenta y entra en el corte siguiente.
4. **Retencion local**: borra los segmentos cuyo ultimo registro queda cubierto por el
   **segundo** snapshot shippeado mas nuevo, y los snapshots locales mas alla de los dos mas
   nuevos. Dos, para que un snapshot mas nuevo corrupto deje un punto de recuperacion local.
   Nunca el segmento activo, nunca los `sealed-*`. Esto es lo que impide que clobbersim llene
   los 25 GiB, y el disco podado sigue arrancando local porque la recuperacion se para sobre
   snapshots.

Los sets "ya subido" solo avanzan en exito, asi que una subida fallida se reintenta en el tick
siguiente sola; el error se loguea como `clobberd: ship: ...`.

### La aritmetica del RPO

Todo lo acknowledgeado hace mas de una cadencia mas una subida esta en S3. Objetivo de diseno
para muerte de disco o AZ: 10 segundos, dos cadencias de margen. Es un objetivo interno hasta
que se mida el lag ack-a-S3-durable en los discos de cada tier (DECISIONS "Segment shipping has
a cadence"). Medido en la epoch 16: chunks ~360 MB/dia, snapshots ~437 MB cada uno (el grueso
del bucket), 53.8 GB en total, ~$1.25/mes.

### El bucket

Bloquea acceso publico, cifra por defecto, y expira todo a los 30 dias por lifecycle (2026-08-25: se queda; retencion permanente es lo que compra un cliente que paga, y partir la
regla entre chunks y snapshots es una linea cuando alguien la pague). Object lock esta diferido
a la primera celda con valor real; la replicacion cross-region esta decidida como universal
(DECISIONS 2026-08-04) y no consta configurada en el sandbox en INVENTORY.

## 7. La vuelta: restore desde el bucket

```
clobberd -restore -journal /data/clobber/journal \
  -ship-bucket clobber-cells-us-east-1 -cell-id sandbox-1
```

`ship.Restore`: se niega si el directorio no esta vacio (restaurar encima de una celda es como
se pisa un journal vivo); lee el lease para saber la epoch; baja el snapshot mas nuevo de esa
epoch y lo escribe con `WriteSnapshot`; baja los segmentos enteros; agrupa los chunks por
segmento, verifica que los offsets encadenen desde cero (un salto es un agujero y se niega),
los concatena y escribe cada segmento durable. Lo que sale es exactamente lo que la
recuperacion espera encontrar en un disco, convenciones de cola rota incluidas: reporta
`snapshot at seq N, journal to seq M` y termina. Arrancar clobberd sobre eso es una decision
aparte, para que un drill inspeccione antes de servir; al arrancar, la celda restaurada reclama
la epoch siguiente, y las subidas tardias de una predecesora todavia viva caen en una epoch
muerta que ningun restore futuro mira.

El drill en miniatura corre en cada push (`journal/ship` tests: shippear, perder el disco,
restaurar, hash del ledger identico, la celda acepta trabajo nuevo). El real corrio el
2026-08-16 desde una maquina limpia: volvio la seq 377,052, segundos detras del vivo, con todos
los tenants intactos. Cadencia del gate M4: mensual, anotando fecha y seq en INVENTORY.

La escalera completa de dominios de falla (proceso, disco, AZ, region) con RPO y RTO por tier
esta en `docs/ARCHITECTURE.md` 7c; el procedimiento operativo en `docs/runbook.md`.

## 8. Leer el archivo sin arrancar nada

El tape (DECISIONS 2026-08-25): `GET /admin/v1/journal` y `/admin/v1/journal/commands` en el
listener admin devuelven el log como paginas JSON, primero del disco y luego de las epochs del
bucket cuando la retencion local ya movio los registros; nunca tocan la goroutine del engine.
Offline, `clobberd -dump -journal DIR [-ship-bucket B -cell-id C]` imprime JSON lines sin abrir
nada para escritura, que es como se lee un directorio restaurado o el archivado de la caida del
2026-08-11 (`/data/clobber/journal-outage-20260811`). `journal.SegmentReader` es el primitivo:
decodifica cualquier stream de bytes y **reporta** la behaviour version en vez de rechazarla,
porque un visor tiene que poder mostrar lo que escribio un engine viejo.

## 9. Lo que no esta construido, para no leerlo de mas

- Un standby que siga el journal del primario y se promueva (M4, `docs/deploying.md`): hoy
  el failover es el volumen en otra instancia o el restore del bucket.
- La renovacion y el desafio del lease (los ~15 s / 60 s de DECISIONS 2026-08-04): hoy el CAS
  ocurre una vez, al arrancar. La fence fisica sigue siendo el single-attach de EBS.
- Object lock y CRR en el bucket del sandbox.
- Un indice de tiempo disperso junto a los snapshots para seeks de meses en el bucket
  (KNOWN-ISSUES 17: el segmento activo de una epoch vieja son miles de chunks de 20 KB).
- El primer fsync en el ack es el techo de throughput de una celda; la escalera por encima esta
  en `docs/scaling-beyond-a-cell.md`.
