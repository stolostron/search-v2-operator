// Copyright Contributors to the Open Cluster Management project
package controllers

import (
	searchv1alpha1 "github.com/stolostron/search-v2-operator/api/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

func (r *SearchReconciler) PGDeployment(instance *searchv1alpha1.Search, configHash string) *appsv1.Deployment {
	deploymentName := postgresDeploymentName
	image_sha := getImageSha(deploymentName, instance)
	log.V(2).Info("Using postgres image ", "name", image_sha)
	deployment := getDeployment(deploymentName, instance)
	postgresqlWorkMem := r.GetDBConfigFromSearchCR(r.context, instance, "WORK_MEM")
	postgresDefaultEnvVars := []corev1.EnvVar{
		newEnvVar("WORK_MEM", postgresqlWorkMem),
	}
	postgresContainer := corev1.Container{
		Name:  deploymentName,
		Image: image_sha,
		Ports: []corev1.ContainerPort{
			{
				Name:          "search-postgres",
				ContainerPort: 5432,
				Protocol:      corev1.ProtocolTCP,
			},
		},
		Env: []corev1.EnvVar{
			newSecretEnvVar("POSTGRESQL_USER", "database-user", "search-postgres"),
			newSecretEnvVar("POSTGRESQL_PASSWORD", "database-password", "search-postgres"),
			newSecretEnvVar("POSTGRESQL_DATABASE", "database-name", "search-postgres"),
			newSecretEnvVar("READONLY_API_PASSWORD", "database-password", apiReadonlySecretName),
			newSecretEnvVar("READONLY_MCP_PASSWORD", "database-password", mcpReadonlySecretName),
		},
		VolumeMounts: []corev1.VolumeMount{
			{
				Name:      "postgresdb",
				MountPath: "/var/lib/pgsql/data",
			},
			{
				Name:      "postgresql-cfg",
				MountPath: "/opt/app-root/src/postgresql-cfg",
			},
			{
				Name:      "postgresql-pre-start",
				MountPath: "/opt/app-root/src/postgresql-pre-start/postgresql-pre-start.sh",
				SubPath:   "postgresql-pre-start.sh",
			},
			{
				Name:      "postgresql-start",
				MountPath: "/opt/app-root/src/postgresql-start",
			},
			{
				Name:      "search-postgres-certs",
				MountPath: "/sslcert",
			},
		},
		ReadinessProbe: &corev1.Probe{
			InitialDelaySeconds: 5,
			TimeoutSeconds:      1,
			ProbeHandler: corev1.ProbeHandler{
				Exec: &corev1.ExecAction{
					Command: []string{"/usr/libexec/check-container"},
				},
			},
		},
		LivenessProbe: &corev1.Probe{
			InitialDelaySeconds: 120,
			TimeoutSeconds:      10,
			ProbeHandler: corev1.ProbeHandler{
				Exec: &corev1.ExecAction{
					Command: []string{"/usr/libexec/check-container", "--live"},
				},
			},
		},
		Lifecycle: &corev1.Lifecycle{
			PreStop: &corev1.LifecycleHandler{
				Exec: &corev1.ExecAction{
					Command: []string{
						"/bin/sh", "-c",
						// disconnect clients, wait for server shutdown, timeout after 55 seconds leaving 5-second terminationGracePeriod
						"pg_ctl stop -D /var/lib/pgsql/data/userdata -m fast -w -t 55",
					},
				},
			},
		},
	}
	args := getContainerArgs(deploymentName, instance)
	if args != nil {
		postgresContainer.Args = args
	}
	env := getContainerEnvVar(deploymentName, instance)
	postgresCurrEnvMap := map[string]struct{}{}
	// Store the env var names in a map for easy lookup
	for _, envVar := range env {
		postgresCurrEnvMap[envVar.Name] = struct{}{}
	}
	for _, envVar := range postgresDefaultEnvVars {
		// if default env vars are not added by the user, add them
		// These env vars are recognized by the image - refer to
		// doc: https://github.com/sclorg/postgresql-container/tree/master/13#environment-variables-and-volumes
		// WORK_MEM is consumed by the startup script from the environment.
		if _, ok := postgresCurrEnvMap[envVar.Name]; !ok {
			env = append(env, envVar)
		}
	}
	postgresContainer.Env = append(postgresContainer.Env, env...)
	postgresContainer.Resources = getResourceRequirements(deploymentName, instance)
	// emptyDir volumes required for readOnlyRootFilesystem: postgres writes to these paths at runtime
	postgresContainer.VolumeMounts = append(postgresContainer.VolumeMounts,
		corev1.VolumeMount{Name: "postgres-run", MountPath: "/var/run/postgresql"},
		corev1.VolumeMount{Name: "postgres-tmp", MountPath: "/tmp"},
		corev1.VolumeMount{Name: "postgres-log", MountPath: "/var/log"},
		// /var/lib/pgsql is the home dir; startup scripts write passwd and other files here.
		// The PVC only covers /var/lib/pgsql/data, so the parent dir needs its own writable mount.
		corev1.VolumeMount{Name: "postgres-home", MountPath: "/var/lib/pgsql"},
	)
	volumes := []corev1.Volume{
		{
			Name: "postgresql-cfg",
			VolumeSource: corev1.VolumeSource{
				ConfigMap: &corev1.ConfigMapVolumeSource{
					LocalObjectReference: corev1.LocalObjectReference{
						Name: postgresConfigmapName,
					},
				},
			},
		},
		{
			Name: "postgresql-pre-start",
			VolumeSource: corev1.VolumeSource{
				ConfigMap: &corev1.ConfigMapVolumeSource{
					LocalObjectReference: corev1.LocalObjectReference{
						Name: postgresConfigmapName,
					},
				},
			},
		},
		{
			Name: "postgresql-start",
			VolumeSource: corev1.VolumeSource{
				ConfigMap: &corev1.ConfigMapVolumeSource{
					LocalObjectReference: corev1.LocalObjectReference{
						Name: postgresConfigmapName,
					},
				},
			},
		},
		{
			Name: "search-postgres-certs",
			VolumeSource: corev1.VolumeSource{
				Secret: &corev1.SecretVolumeSource{
					DefaultMode: &certDefaultMode,
					SecretName:  postgresSecretName,
				},
			},
		},
	}
	postgresVolume := getPostgresVolume(instance)
	volumes = append(volumes, postgresVolume,
		corev1.Volume{
			Name:         "postgres-run",
			VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}},
		},
		corev1.Volume{
			Name:         "postgres-tmp",
			VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}},
		},
		corev1.Volume{
			Name:         "postgres-log",
			VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}},
		},
		corev1.Volume{
			Name:         "postgres-home",
			VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}},
		},
	)
	postgresContainer.ImagePullPolicy = getImagePullPolicy(deploymentName, instance)
	postgresContainer.SecurityContext = getContainerSecurityContext()
	deployment.Spec.Replicas = getReplicaCount(deploymentName, instance)

	// Annotate the pod template with a config hash so ConfigMap changes trigger a rollout.
	if deployment.Spec.Template.Annotations == nil {
		deployment.Spec.Template.Annotations = map[string]string{}
	}
	deployment.Spec.Template.Annotations["search.open-cluster-management.io/postgres-config-hash"] = configHash

	deployment.Spec.Template.Spec.SecurityContext = getPodSecurityContext()
	deployment.Spec.Template.Spec.Containers = []corev1.Container{postgresContainer}
	deployment.Spec.Template.Spec.Volumes = volumes
	deployment.Spec.Template.Spec.ServiceAccountName = getPostgresServiceAccountName()

	// Use a recreate strategy to reduce the possibility of data corruption.
	// With the recreate strategy the existing postgres pod will be terminated before the new one starts.
	deployment.Spec.Strategy = appsv1.DeploymentStrategy{
		Type: appsv1.RecreateDeploymentStrategyType,
	}
	// Increase the termination grace period to allow connections to finish.
	terminationGracePeriodSeconds := int64(60) // 1 minutes
	deployment.Spec.Template.Spec.TerminationGracePeriodSeconds = &terminationGracePeriodSeconds

	if getNodeSelector(deploymentName, instance) != nil {
		deployment.Spec.Template.Spec.NodeSelector = getNodeSelector(deploymentName, instance)
	}
	if getTolerations(deploymentName, instance) != nil {
		deployment.Spec.Template.Spec.Tolerations = getTolerations(deploymentName, instance)
	}
	err := controllerutil.SetControllerReference(instance, deployment, r.Scheme)
	if err != nil {
		log.V(2).Info("Could not set control for search-postgres deployment")
	}
	return deployment
}

func newSecretEnvVar(name, key, secretName string) corev1.EnvVar {
	return corev1.EnvVar{
		Name: name,
		ValueFrom: &corev1.EnvVarSource{
			SecretKeyRef: &corev1.SecretKeySelector{
				Key: key,
				LocalObjectReference: corev1.LocalObjectReference{
					Name: secretName,
				},
			},
		},
	}
}
