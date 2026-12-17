# El modelo de memoria de una celda, y el presupuesto de un deploy

2026-09-01. Que ocupa una celda en RAM, que parte crece con el libro y que parte crece con el
RATE, y cuanta memoria hace falta para que un deploy no OOMee. Sale de una pregunta
sobre el buffer para deploys memory safe, despues de la conversacion del hub y el handover
(DECISIONS 2026-09-01, las tres entradas de ese dia).

Maquina de la medicion nueva: laptop M1, go1.25.0 darwin/arm64, `go test ./engine/`. Los numeros
de produccion son de sandbox-1 (t4g.medium, 4 GiB, `GOMEMLIMIT=2560MiB`) y estan en
`deploy/INVENTORY.md`, fila History.

## 1. Lo que ya estaba medido

De `docs/PERFORMANCE.md` seccion 3, sin cambios:

| Objeto | Costo |
| --- | --- |
| Orden resting | 245 B de heap vivo, ~410 B residentes a 1M ordenes |
| Nivel de precio | 52 B |
| Cuenta fondeada | 294 B |
| Mercado | ~500 B |
| Ventana de ordenes terminadas (por tenant) | 10.000 ordenes, ~2,4 MiB, ACOTADA |
| Tenant Production perfilado (10K cuentas, 20 mercados, 5K resting) | 6,5 MiB |
| Residente contra heap vivo | ~1,6x a GOGC por defecto |

El "retained order leak" de `2026-08-engine-cost.md` (207 B por comando, lineal para siempre) esta
CERRADO: las ordenes terminadas viven en una ventana acotada cuyo desalojo es estado
determinista. Esa seccion queda como historia.

## 2. Lo que faltaba: cuanto cuesta un comando en la ventana de idempotencia

La parte de la memoria que crece con el rate, no con el libro. `idemWindowNanos` son 24 horas
fijas (`engine/state.go`), es la ventana de replay que el contrato publica, y cada comando que
llega con Idempotency-Key deja un registro por 24 horas: la huella del request mas los eventos
que emitio, codificados en un arena sin punteros.

Harness temporal (borrado despues de correr; 20.000 comandos por forma, `IdemStats` para el
arena y `runtime.MemStats` alrededor con GC forzado para el heap):

| Forma del comando | Arena | Heap vivo total |
| --- | --- | --- |
| `Credit` (un evento) | **55,2 B/registro** | 307,5 B/comando |
| `PlaceOrder` que queda resting | **180,0 B/registro** | 765,4 B/comando (deja 20.000 resting) |
| `PlaceOrder` que cruza | **366,4 B/registro** | 751,6 B/comando (deja 0 resting) |

El arena es solo los eventos codificados. El heap vivo total incluye ademas la entrada del mapa
`idem` (clave de 32 bytes mas el record) y la contabilidad de la ventana de terminadas. La forma
que cruza es la mas cara en eventos (accept, trade, dos fills, deltas) y deja cero libro: **751 B
por comando que viven 24 horas y despues se liberan**.

Coeficiente para el modelo, flujo mixto de ordenes: **b = 600 B por comando**, entre las dos
formas de PlaceOrder.

## 3. Contraste con produccion

sandbox-1, lectura del 2026-08-28 21:53 UTC via pprof (INVENTORY): heap 2,10 GB, de los cuales el
arena de idempotencia son **1,35 GiB** (1.380 chunks de 1 MiB), RSS 2,23 GB despues de un GC
forzado. El sim venia corriendo a `-rate 30` hasta 38 minutos antes.

Prediccion del modelo: 30 cmd/s x 86.400 s x 366 B = 950 MB de arena. Medido 1,35 GiB. Dentro del
40% con un rate que no fue constante las 24 horas, asi que el coeficiente se sostiene.

La lectura importante: **el arena es el 64% del heap de la celda.** Ni el libro ni las cuentas ni
los mercados, que juntos son ruido a esta escala.

### 3b. El estado estacionario de sandbox, medido el 2026-09-01

Los bots de la demo se reiniciaron el 2026-08-31 a las 05:19 UTC. `clobber_idem_bytes` de
`env_demo`, una lectura por hora en New Relic, sube de 185,5 MiB (23:40 UTC) a 196,3 MiB (04:40)
y queda plana catorce horas seguidas en 196,5 MiB y 483,9 k registros: la meseta llega
exactamente 24 horas despues del reinicio, que es la curva que la seccion 5 pedia ver, a la tasa
de la demo. De ahi salen los primeros coeficientes con trafico real y no sintetico:

| Tenant | Registros | Arena | B por registro | Comandos con clave / s | Estado |
| --- | --- | --- | --- | --- | --- |
| `env_demo` (bots, mezcla real) | 483.882 | 205,0 MB | **424** | 5,6 | medido, plano 14 h |
| `env_solada` (market maker cruzado) | 25.917 | 8,49 MB | **328** | 0,3 | medido |
| `env_ae6d95e738b1` (sin trafico) | 246.076 | 107,7 MB | 438 | 0 | congelado |

Dos lecturas. La mezcla real de la demo cuesta 424 B de arena por comando con clave, arriba de
la orden que cruza sintetica (366 B): un cruce real arrastra mas eventos. Y **un tenant sin
trafico no drena nunca**: la expiracion corre cuando llega un comando de ese tenant (es una
funcion pura del log, por eso replay reproduce el estado), asi que `env_ae6d95e738b1` lleva dias
en 107,7 MB exactos. Correcto por diseño, y una cuenta a cobrar en el presupuesto de una celda
compartida: la ventana de un tenant dormido no se va sola, y con muchos tenants dormidos la
celda carga sus ultimas 24 horas de actividad para siempre.

La celda entera ese dia: 321 MB en la ventana, el 12% de los 2.560 MiB de GOMEMLIMIT, RSS 933
MiB una vez asentado el restore del deploy de la tarde (CLO-65 lo puso en un chart y en una
alerta al 50%). Que la serie sea plana a 5,6/s tambien dice que no hay leak a esa tasa.

## 4. El modelo

```
heap ≈ Σ_tenants[ 245·resting + 294·cuentas + 500·mercados + 52·niveles + 2,4 MiB·ventana ]
     + R · 86400 · b            R = comandos/s con Idempotency-Key, b ≈ 600 B
RSS  ≈ 1,6 · heap               a GOGC por defecto; menos con GOMEMLIMIT, pagado en CPU
```

sandbox-1 tiene `GOMEMLIMIT=2560MiB` y ahi la relacion medida fue RSS/heap ≈ 1,06, no 1,6: el
limite hace trabajar mas al colector a cambio de residente. Es el mismo lever de PERFORMANCE
("resident memory is about 1.6x live heap") visto del otro lado.

## 5. El techo que sale de esto, medido el 2026-09-02

Con 2,56 GiB de presupuesto de heap, la ventana sola satura en:

	2,56 GiB / (86.400 s · 600 B) ≈ 53 comandos/s sostenidos

Contra el techo de disco de la misma caja, gp3, 2.434 comandos/s. **La memoria es unas 50 veces
mas ajustada que el disco**, y es la restriccion que decide la capacidad de una celda compartida,
no el fsync. La aritmetica hacia arriba, que es la que hay que verificar antes de que nadie la
publique: la celda compartida modelada (685 cmd/s con 1.755 tenants Production) pediria
685 · 86.400 · 600 B ≈ **35 GB de RAM solo para la ventana**, contra un presupuesto de celda de
~$125/mes. Eso no cierra, y es aritmetica desde coeficientes medidos, no una medicion de una
celda llena: la medicion que falta es una celda con carga sostenida y varios tenants durante mas
de 24 horas, que es el tiempo que tarda la ventana en llegar a su estado estacionario.

Si el numero se sostiene, las salidas son de producto y no de codigo: acortar la ventana (es el
contrato, "at least 24 hours"), moverla fuera del heap del engine (rompe el determinismo tal como
esta hoy: la ventana ES estado del engine y viaja en el snapshot), o cobrar la RAM.

### 5b. Medido, la caja scratch (CLO-66)

`scratch-window-1`, t4g.large (8 GiB), `GOMEMLIMIT=6144MiB`, clobberd `2ae1120`, `clobberload
-idem` a 50 comandos con clave por segundo, mezcla de ramp con precios al azar entre 0,30 y 0,70,
un solo tenant, sin proyeccion y sin shipping. **Ese binario es el modelo VIEJO**, con las
respuestas guardadas en el engine las 24 horas enteras: lo que mide es la linea de base
"respuestas en el engine", que es contra lo que se compara el modelo del 2026-09-02 (las claves
24 horas en el engine, las respuestas cinco minutos; DECISIONS, "La ventana guarda sus claves en
el engine y sus respuestas en la proyeccion").

Diecisiete horas de curva, una lectura por hora en New Relic (`cell = 'scratch-window-1'`,
cuenta propia):

| T+ | Registros | Arena | B de arena por registro | RSS |
| --- | --- | --- | --- | --- |
| 0,25 h | 39.026 | 22,2 MiB | 597,3 | 84 MiB |
| 1,25 h | 219.462 | 125,9 MiB | 601,4 | 394 MiB |
| 3,25 h | 579.971 | 334,4 MiB | 604,5 | 936 MiB |
| 6,25 h | 1.119.268 | 643,5 MiB | 602,8 | 1.759 MiB |
| 9,25 h | 1.659.695 | 950,6 MiB | 600,6 | 2.422 MiB |
| 12,25 h | 2.200.393 | 1.259,5 MiB | 600,2 | 3.341 MiB |
| 15,25 h | 2.740.960 | 1.568,3 MiB | 600,0 | 3.781 MiB |
| 17,25 h | 3.100.859 | 1.774,1 MiB | 599,9 | 4.255 MiB |

**La tasa: 50,03 registros con clave por segundo**, sobre 17 horas (3.061.833 registros en 61.200
segundos), que es exactamente lo que el generador dice que manda. La ventana no perdio ni
absorbio un registro en 17 horas.

**El coeficiente: `b` = 600 B de arena por comando con clave, medido.** La serie arranca en 597,
sube a 604,5 a las tres horas y baja monotonamente a 599,9, que es el ruido de los chunks de 1
MiB amortizandose sobre mas registros. **La aritmetica de esta seccion usaba 600 y era la
correcta para esta mezcla**, mas cara que la de la demo (424 B) porque el ramp cruza mas: un
cruce arrastra mas eventos, y esta mezcla cruza casi siempre.

**Lo que la aritmetica no tenia, y es lo que decide una caja: el RSS.** La pendiente, que quita
la base fija del proceso, entre T+1,25 h y T+17,25 h:

	ΔRSS / Δregistros = 3.860,5 MiB / 2.881.397 = **1.405 B de RSS por comando con clave**

contra 600 B de arena: **un byte de ventana cuesta 2,34 bytes de residente** con el colector en
GOGC por defecto y el limite todavia sin morder. Es el doblado de GOGC visto desde afuera, y es
la correccion con dientes a la seccion 4, que modela `RSS ~= 1,6 x heap`: cuando el heap es casi
todo arena, la ventana misma es lo que fija el proximo objetivo del colector, asi que el factor
es sobre la ventana y no sobre el heap ya asentado. El techo de una caja se calcula con 1.405, no
con 600:

	3.831 MiB utiles / (86.400 s x 1.405 B) ≈ **33 comandos con clave/s** en la caja de 4 GiB

contra los 53 de la aritmetica de arriba: el modelo viejo era optimista 1,6x. (Con GOMEMLIMIT
mordiendo el factor baja hacia 1,06, medido en seccion 4, y se paga en CPU del colector; esta
caja tiene 6 GiB de limite y a las 17 horas va por 4,25 GiB, asi que todavia no lo paga.)

**Cuanto de la ventana son claves y cuanto respuestas.** Las dos mitades por registro, del
desglose medido en sandbox-1 el 2026-09-01 (DECISIONS, "El tenant pesa por la ventana de
idempotencia"): la clave cuesta **72 B** en el snapshot (dos hashes de 32 y el timestamp) y la
respuesta cuesta el arena, aca 600 B. En la meseta de esta caja, 4,32 millones de registros:

| Mitad | Por registro | En la meseta | Parte |
| --- | --- | --- | --- |
| Claves (el arbitro) | 72 B | 311 MB | **10,7%** |
| Respuestas (el arena) | 600 B | 2.594 MB | **89,3%** |

**Nueve de cada diez bytes de la ventana son respuestas**, y desde el 2026-09-02 esos bytes viven
cinco minutos en el engine y el resto de las 24 horas en la proyeccion. La misma caja bajo el
modelo nuevo pediria 311 MB de claves mas 9 MB de respuestas calientes (300 s x 50/s x 600 B),
un noveno de lo que esta midiendo. Medido del lado de la sandbox el mismo dia: `env_demo` paso
de 242,7 MB de snapshot a 38,9 MB con los mismos 482 mil registros arbitrando, y `clobber_idem_bytes`
de 205,7 MB a 1,35 MB.

**Que queda de los 35 GB.** La aritmetica de arriba (685 cmd/s x 86.400 x 600 B) queda
**confirmada por el coeficiente medido**: la celda compartida modelada pedia 35,5 GB de arena, y
con la pendiente de RSS pedia 83 GB de residente. Bajo el modelo nuevo el termino del arena se
derrumba a cinco minutos (123 MB) y lo que queda es el indice: 59,2 millones de registros a 128 B
estructurales (la clave de 32, el `idemRecord` de 56, el lugar en `idemQueue` de 40) son ~7,6 GB
de heap vivo, unos 18 GB de residente con GOGC por defecto o ~8 GB con GOMEMLIMIT mordiendo. Eso
entra en una caja de 16 GiB dentro del presupuesto de ~$125/mes, que es la diferencia entre "no
cierra" y "cierra". Sigue siendo aritmetica: la pendiente del indice no esta medida (seccion 8),
y es lo unico que la decision de CLO-70 deja anotado como disparador.

### 5c. La meseta, medida el 2026-09-03 sobre la corrida completa

La corrida llego a su estado estacionario y la caja se termino sola a las 23:50 UTC del
2026-09-02, verificado con `describe-instances` (sin instancia y sin volumen huerfano). Todo lo
que sigue se leyo de New Relic, `cell = 'scratch-window-1'`, que guarda `Metric` 13 meses. Lo que
NO se leyo a tiempo y se fue con la caja: `/var/log/clobberload.log` (el reporte de etapa del
generador, o sea p50, p99 y refusals del lado del cliente) y el `journalctl` del restart.

| | Predicho | Medido, T+24,15 h (2026-09-02 20:00 UTC) |
| --- | --- | --- |
| registros | 4.322.592 | **4.274.966** (98,9%) |
| arena | ~2.473 MiB | **2.440,6 MiB** (98,7%) |
| `b`, por comando con clave | 600 B | **598,6 B** |

La curva se aplano en T+24 h exacto y de ahi bajo 1% en cuatro horas, asi que **no hay leak**: esa
bajada es el generador que se atrasa, no la ventana que crece (ver el throughput mas abajo).
`b` cayo monotono de 604,5 a 598,6 a lo largo de las 28 horas, que es la granularidad del chunk
de 1 MiB amortizandose, y **la aritmetica de la seccion 5 uso 600 y estuvo bien.**

**El restart con la ventana llena, que es el punto que le faltaba a la seccion 6.** El timer
reinicio `clobberd` a las 21:22 UTC con 4,23 millones de registros adentro, y desde un snapshot
de 3,5 horas de viejo (el disco, mas abajo), asi que ademas replayo unos 900 mil comandos:

| | |
| --- | --- |
| RSS asentado antes | 4.652 MiB |
| **pico durante el restore** | **5.916 MiB** |
| RSS asentado despues, la misma ventana | **4.005 MiB** |
| transitorio sobre el asentado de despues | **+1.911 MiB** |
| oscuridad | **40 a 60 s** |

La oscuridad sale de `clobber.journal_seq`, que es mas fino que el contador de comandos: avanzo
11.250 en los 180 s que cruzan el restart, contra los ~14.700 que hubiera avanzado sirviendo, o
sea unos 43 s de deficit, y ningun bucket de un minuto quedo en cero completo. **El contador
`clobber.commands.count` marca dos minutos en cero y miente**, porque es un delta que arranca de
nuevo con el proceso: quien mida esto de nuevo tiene que mirar el seq.

**Un proceso reiniciado es mas chico y mas rapido que el que crecio ahi**, con la misma ventana:

| | Antes del restart | Despues |
| --- | --- | --- |
| RSS con 4,23 M de registros | 4.652 MiB | **4.005 MiB** (14% menos) |
| comandos por minuto, la misma carga ofrecida | 4.220 | **4.930** |
| `ack_seconds.p99` del peor minuto | 250 ms | **25 a 50 ms** |

El generador pedia 91 req/s (5.460 req/min) y antes del restart entregaba 4.674: **la ventana
llena bajo el modelo viejo se comia el 14% del throughput en GC**, y el restart lo devolvio
entero. Eso tambien explica la meseta que baja despues de T+24 h, que es insercion atrasada
contra un desalojo que replica la tasa plena de 24 horas antes. Para el deploy la lectura es
doble: migrar no solo evita el corte, ademas **compacta**, y una celda que nunca se mueve paga un
impuesto de GC que la migrada no paga.

**Lo que la corrida encontro sin buscarlo: una celda que no shipea nunca poda sus snapshots.**
La caja junto 21 snapshots, 28,6 GB en un volumen de 30, con el ultimo exitoso a las ~18:00 UTC y
375 MB libres al final, o sea el snapshotter llevaba 6,7 horas fallando (por eso el restore de
arriba replayo 3,5 horas). `keepSnapshots = 2` vive en `journal/ship/ship.go:56` y solo borra lo
ya shipeado, y sin `-ship-bucket` no hay shipper. El slot de blue green si shipea
(`deploy/sandbox/deploy-bluegreen.sh:432`), asi que no es un bug vivo del deploy: es una trampa
para toda celda de drill, scratch o restore. CLO-125.

**Y el recordatorio de que este binario es el modelo viejo.** De los 598,6 B por registro, 72 B
son la clave: **12% claves, 88% respuestas**. El mismo tenant bajo el modelo del 2026-09-02
tendria ~305 MB de claves mas ~9 MB de respuestas calientes en lugar de 2.440 MiB, ocho veces
menos para snapshotear y para mandar en una migracion. Eso no esta medido y es CLO-126.

## 6. El presupuesto de un deploy

Lo que motivo la medicion. Tres formas de deploy y su pico, con la celda de hoy (RSS 2,2 GiB) en
una caja de 4 GiB (3.831 MiB utiles):

| Forma | Pico | Entra hoy |
| --- | --- | --- |
| Restart in place (lo que se hace) | el transitorio de restore, **medido 1.770 MB** con un snapshot de 271 MB el 2026-08-30, y **+1.911 MiB con 40 a 60 s de oscuridad** con la ventana llena y un snapshot de 1,36 GB el 2026-09-02 (seccion 5c) | si, medido |
| Handover, dos procesos, misma caja | RSS viejo + pico del nuevo ≈ 2,2 + 2,5 = **4,7 GiB** | **no** (con el RSS del modelo viejo; ver 6b, hoy si) |
| Handover entre cajas (standby / hub) | una celda por caja, no hay duplicacion | si |
| Dos celdas en una caja (CLO-41) y ademas handover | 3x | no |

**La regla del buffer, para un handover en la misma caja:**

	RAM ≥ 2 · RSS + transitorio_de_restore + overhead del host (~400 MB)
	    ≈ 2,3 · RSS + 400 MB

Con la celda de hoy son ~5,5 GiB, o sea t4g.large (8 GiB) como minimo. Y un detalle operativo que
no es obvio: **`GOMEMLIMIT` es por proceso y el presupuesto es de la caja**. Dos clobberd con
`GOMEMLIMIT=2560MiB` cada uno apuntan a 5 GiB en una caja de 4: hay que bajarlo a la mitad
mientras dure el handover, o los dos procesos van a creer que tienen lugar.

**La conclusion que contesta la pregunta:** el deploy sin downtime memory safe es el standby en
una segunda caja, no dos procesos en una. Es el mismo hub de la entrada del fan-out, otra vez, y
por una razon completamente distinta. **Esta conclusion duro un dia: la seccion 6b la da vuelta
con la medicion del 2026-09-02.**

### 6b. La restriccion se cayo sola, medido el 2026-09-02

Toda la seccion 6 esta calculada sobre un RSS de 2,2 GiB, que es el de la celda **antes** de que
las respuestas salieran del engine ese mismo dia (DECISIONS, "La ventana guarda sus claves en el
engine y sus respuestas en la proyeccion"). Leido en New Relic sobre `sandbox-1`, la misma carga a
los dos lados del cambio:

| | 2026-08-31 (respuestas 24 h en el engine) | 2026-09-02 (respuestas 5 min) |
| --- | --- | --- |
| registros arbitrando | 484.027 | 481.932 |
| `clobber.idem_bytes` | 196,5 MiB | **1,7 MiB** |
| `clobber.process_rss_bytes`, pico | 2.121,6 MiB | **890,2 MiB** |

Los registros arbitrando son practicamente los mismos, asi que las dos columnas son la misma celda
haciendo el mismo trabajo, no dos cargas distintas. Aplicando la regla de arriba sin cambiarla:

	con RSS 2.122 MiB:  2,3 x 2.122 + 400 = 5.281 MiB  ->  no entra en 3.831
	con RSS   890 MiB:  2,3 x   890 + 400 = **2.447 MiB**  ->  **entra, con 1,4 GiB de sobra**

**El handover de dos procesos en la misma caja entra hoy en la t4g.medium**, que es lo contrario de
lo que dice la fila de la tabla y la conclusion de arriba. Lo que no cambia es el detalle operativo
del `GOMEMLIMIT` por proceso: sigue habiendo que bajarlo a la mitad mientras dure el solapamiento,
y el transitorio de restore con la ventana llena bajo el modelo nuevo sigue sin medirse (seccion 8).

La leccion que vale mas que el numero: **cuando una decision se apoya en una medicion, la fecha de
la medicion es parte de la decision.** Esta seccion se escribio el 2026-09-01, el cambio que la
invalida entro el 2026-09-02, y en el medio se cancelo CLO-41 y se escribio CLO-96 citandola. Ver
DECISIONS 2026-09-02, "El deploy sin downtime: la memoria dejo de ser la restriccion".

## 7. Paginar la ventana: si, pero no con swap

La pregunta que sigue naturalmente a la seccion 5, porque a 2.000 cmd/s el modelo da unos 130 GB
y eso no escala por mas caja que se compre. La ventana tiene el perfil de acceso ideal para no
estar en RAM: se escribe una vez, casi nunca se lee (un hit es un reintento real del cliente) y
se borra a las 24 horas en orden FIFO. Es un log con TTL, que es lo que el journal ya es.

**Swap no, y esta medido en esta caja.** El colector camina el heap, asi que una pagina fria que
el kernel desalojo vuelve a entrar en el proximo mark: 633 MiB residentes con 1,66 GiB en swap
dieron 28 a 38% de iowait, y el incidente del colector del 2026-08-28 clavo los dos cores con la
celda contestando catorce comandos por segundo. CLO-2 es sacar el swapfile, no apoyarse en el.

**mmap del arena si, y ya esta en la forma correcta.** Los chunks son de 1 MiB, `[]byte`, sin un
solo puntero, apilados por el frente y tirados enteros por atras (`idemChunkBytes`, hecho el
2026-08-28 por el costo de marcado). El colector no toca esas paginas, asi que respaldarlas con
un archivo mapeado hace que la decision del kernel se sostenga, que es la diferencia entera con
el swap. Baja el residente por comando de ~600 a ~330 B: cambia el factor, no la curva.

**El muro que queda es el indice.** `ts.idem` (mapa de 32 B de clave a 56 B de record) mas
`idemQueue` (40 B) son ~163 B por registro que no se van con el arena: 28 GB a 2.000 cmd/s. La
salida tiene tres piezas y la tercera es la que importa: el indice tambien a un archivo mapeado
(direccionamiento abierto, ~21 GB), y **un filtro de Bloom en RAM como respuesta negativa**, ~215
MB con 10 bits por registro para 172,8 millones. Contesta "nunca vi esta clave" sin tocar disco
para el 99% largo de los requests, y solo un reintento real paga un page fault. La expiracion es
rotar cuatro filtros de seis horas, determinista porque la manda el timestamp del comando, igual
que el barrido. Con las tres piezas el residente deja de depender del rate.

**El determinismo queda intacto**, y es la razon por la que esta es la salida y no "mover la
ventana a Redis o Postgres": mmap cambia donde viven los bytes, no lo que significan, asi que un
replay y un standby reconstruyen la misma ventana. Sacarla de la maquina de estados mataria la
promesa de que el log reproduce el estado. Precedente en el codigo: `idemSpansDropped` ya es un
modo de ventana sin spans (prueba la clave por `RequestHash` y no guarda los eventos), usado por
la copia del projector, asi que el corte entre el indice y la respuesta ya existe.

**Lo que paginar no arregla: el snapshot.** La ventana viaja adentro (por eso los snapshots de
apagado pesan 271 a 833 MB), asi que un arena de 63 GB es un snapshot de 63 GB, y la migracion
hoy lo bufferea entero como un `[]byte` en el control plane (`cellSnapshot` devuelve `[]byte`,
`cellMerge` lo recibe igual). La salida natural es que el arena se embarque como el journal:
incremental, por chunk, que es lo que ya es.

Nada de esta seccion esta construido ni medido: los 215 MB y los 21 GB son aritmetica de
estructuras conocidas. Lo medido es lo que cuesta hoy y por que el swap no sirve.

## 8. Lo que no esta medido aca

- El transitorio de restore como funcion del tamaño del snapshot: hay dos puntos (1.770 MB para
  un snapshot de 271 MB el 2026-08-30, +1.911 MiB para uno de 1,36 GB mas 3,5 h de journal el
  2026-09-02, seccion 5c) y ninguna curva. Los dos son del modelo viejo; bajo el nuevo, con la
  ventana en claves, no hay ninguno. CLO-126.
- ~~La celda llena durante mas de 24 horas a una tasa donde la RAM es la restriccion~~: medida,
  CLO-66, seccion 5b. `b` = 600 B de arena y 1.405 B de RSS por comando con clave, sobre 17 horas
  de curva perfectamente lineal a 50,03/s.
- La pendiente del **indice** (las claves solas) en heap y en residente. Es lo que quedo siendo la
  ventana desde el 2026-09-02, y es lo unico que sostiene el disparador de CLO-70: los 128 B
  estructurales por registro son aritmetica desde el tamaño de las estructuras, no una pendiente
  medida como la de seccion 5b. Se mide igual que esta: una caja a tasa fija mas de 24 horas, con
  el binario nuevo. **Es la unica linea de esta seccion que sigue abierta, y es CLO-126.**
- El costo de la ventana con la mezcla de un cliente real: medido para la demo (424 B) y el
  corredor (328 B), seccion 3b; falta un cliente con ordenes que descansan mas que cruzan.
