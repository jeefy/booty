package platform

import (
	"fmt"
	"strings"
)

// argoCDConfigPatches are the ConfigMaps Booty layers over the upstream
// install manifest. Day-0 applies them with their own field manager (so the
// install.yaml apply does not strip them) and the GitOps kustomization
// patches the same data in, keeping both renders identical.
func argoCDConfigPatches(st State) string {
	return fmt.Sprintf(`apiVersion: v1
kind: ConfigMap
metadata:
  name: argocd-cmd-params-cm
  namespace: argocd
data:
  server.insecure: "true"
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: argocd-cm
  namespace: argocd
data:
  url: %q
`, "https://"+st.ServiceHost("argocd"))
}

func renderArgoCDKustomization(st State) string {
	var b strings.Builder
	b.WriteString("apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nnamespace: argocd\nresources:\n")
	b.WriteString("  - " + DefaultArgoCDInstallURL + "\n")
	if st.Monitoring == MonitoringPrometheus {
		b.WriteString("  - servicemonitors.yaml\n")
	}
	b.WriteString("patches:\n")
	// Patches match before the namespace transformer runs, so they must not
	// name a namespace (install.yaml objects have none).
	patches := strings.ReplaceAll(argoCDConfigPatches(st), "  namespace: argocd\n", "")
	for _, doc := range strings.Split(patches, "---\n") {
		b.WriteString("  - patch: |\n")
		for _, line := range strings.Split(strings.TrimRight(doc, "\n"), "\n") {
			b.WriteString("      " + line + "\n")
		}
	}
	return b.String()
}

// renderArgoCDServiceMonitors scrapes the metrics Services shipped by the
// upstream install manifest (prometheus monitoring mode only).
func renderArgoCDServiceMonitors() string {
	var b strings.Builder
	for i, svc := range []string{"argocd-metrics", "argocd-server-metrics", "argocd-repo-server"} {
		if i > 0 {
			b.WriteString("---\n")
		}
		fmt.Fprintf(&b, `apiVersion: monitoring.coreos.com/v1
kind: ServiceMonitor
metadata:
  name: %s
  namespace: argocd
  annotations:
    argocd.argoproj.io/sync-options: SkipDryRunOnMissingResource=true
spec:
  selector:
    matchLabels:
      app.kubernetes.io/name: %s
  endpoints:
    - port: metrics
`, svc, svc)
	}
	return b.String()
}

// RenderGiteaManifest is the single Gitea definition: Booty applies it on
// Day-0 and commits it to gitea/gitea.yaml for Argo CD to adopt.
func RenderGiteaManifest(st State) []byte {
	dbEnv := `            - name: GITEA__database__DB_TYPE
              value: sqlite3
`
	if st.GiteaDB == GiteaDBPostgres {
		dbEnv = `            - name: GITEA__database__DB_TYPE
              value: postgres
            - name: GITEA__database__HOST
              value: gitea-db-rw.gitea.svc.cluster.local:5432
            - name: GITEA__database__NAME
              value: gitea
            - name: GITEA__database__USER
              valueFrom:
                secretKeyRef:
                  name: gitea-db-app
                  key: username
            - name: GITEA__database__PASSWD
              valueFrom:
                secretKeyRef:
                  name: gitea-db-app
                  key: password
`
	}
	host := st.ServiceHost("gitea")
	common := `            - name: GITEA_WORK_DIR
              value: /var/lib/gitea
` + dbEnv + `            - name: GITEA__security__INSTALL_LOCK
              value: "true"
            - name: GITEA__server__ROOT_URL
              value: "http://` + host + `/"
            - name: GITEA__server__SSH_DOMAIN
              value: "` + host + `"
`
	return []byte(fmt.Sprintf(`---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: gitea-data
  namespace: gitea
spec:
  accessModes:
    - ReadWriteOnce
  resources:
    requests:
      storage: 5Gi
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: gitea
  namespace: gitea
  labels:
    app.kubernetes.io/name: gitea
spec:
  replicas: 1
  strategy:
    type: Recreate
  selector:
    matchLabels:
      app.kubernetes.io/name: gitea
  template:
    metadata:
      labels:
        app.kubernetes.io/name: gitea
    spec:
      initContainers:
        - name: init-admin
          image: %[1]s
          # args, not command: the rootless image entrypoint must run first to
          # write /etc/gitea/app.ini, or "gitea migrate" exits on MustInstalled.
          args:
            - /bin/sh
            - -ec
            - |
              gitea migrate
              if ! gitea admin user list --admin | awk '{print $2}' | grep -Fxq "$GITEA_ADMIN_USER"; then
                gitea admin user create --admin \
                  --username "$GITEA_ADMIN_USER" \
                  --password "$GITEA_ADMIN_PASSWORD" \
                  --email "admin@homelab.local" \
                  --must-change-password=false
              fi
          env:
%[2]s            - name: GITEA_ADMIN_USER
              valueFrom:
                secretKeyRef:
                  name: gitea-admin
                  key: username
            - name: GITEA_ADMIN_PASSWORD
              valueFrom:
                secretKeyRef:
                  name: gitea-admin
                  key: password
          volumeMounts:
            - name: data
              mountPath: /var/lib/gitea
      containers:
        - name: gitea
          image: %[1]s
          ports:
            - name: http
              containerPort: 3000
          env:
%[2]s            - name: GITEA__service__DISABLE_REGISTRATION
              value: "true"
          volumeMounts:
            - name: data
              mountPath: /var/lib/gitea
      volumes:
        - name: data
          persistentVolumeClaim:
            claimName: gitea-data
---
apiVersion: v1
kind: Service
metadata:
  name: gitea-http
  namespace: gitea
spec:
  # NodePort: host-network Booty reaches Gitea on 127.0.0.1:%[3]d.
  type: NodePort
  selector:
    app.kubernetes.io/name: gitea
  ports:
    - name: http
      port: 3000
      targetPort: 3000
      nodePort: %[3]d
`, GiteaBootstrapImage, common, DefaultGiteaNodePort))
}
