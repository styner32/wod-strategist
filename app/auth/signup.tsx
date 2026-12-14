import { TacticalTheme } from "@/constants/theme";
import { t, useLocale } from "@/features/i18n";
import { authStyles as styles } from "@/features/auth/styles";
import { useAuthStore } from "@/features/auth/useAuthStore";
import { router } from "expo-router";
import { StatusBar } from "expo-status-bar";
import React, { useState } from "react";
import {
  ActivityIndicator,
  Alert,
  KeyboardAvoidingView,
  Platform,
  ScrollView,
  Text,
  TextInput,
  TouchableOpacity,
  View,
} from "react-native";
import { SafeAreaView } from "react-native-safe-area-context";

const T = TacticalTheme.light;
const USERNAME_REGEX = /^[a-z0-9_]{3,20}$/;

export default function SignupScreen() {
  useLocale();
  const [username, setUsername] = useState("");
  const [password, setPassword] = useState("");
  const [confirmPassword, setConfirmPassword] = useState("");
  const [loading, setLoading] = useState(false);
  const signup = useAuthStore((s) => s.signup);

  const handleSignup = async () => {
    const trimmedUsername = username.trim().toLowerCase();

    if (!USERNAME_REGEX.test(trimmedUsername)) {
      Alert.alert(t("common.error"), t("auth.usernameInvalid"));
      return;
    }
    if (password.length < 8) {
      Alert.alert(t("common.error"), t("auth.passwordTooShort"));
      return;
    }
    if (password !== confirmPassword) {
      Alert.alert(t("common.error"), t("auth.passwordMismatch"));
      return;
    }

    setLoading(true);
    try {
      await signup(trimmedUsername, password);
      router.replace("/" as any);
    } catch (e: any) {
      const msg = e?.message || "";
      if (msg.includes("409")) {
        Alert.alert(t("common.error"), t("auth.usernameTaken"));
      } else {
        Alert.alert(t("common.error"), t("auth.signupFailed"));
      }
    } finally {
      setLoading(false);
    }
  };

  return (
    <SafeAreaView style={styles.container}>
      <StatusBar style="dark" />
      <KeyboardAvoidingView
        style={{ flex: 1 }}
        behavior={Platform.OS === "ios" ? "padding" : undefined}
      >
        <ScrollView
          contentContainerStyle={styles.content}
          keyboardShouldPersistTaps="handled"
        >
          <View style={styles.header}>
            <View style={styles.eyebrowRow}>
              <View style={styles.eyebrowDot} />
              <Text style={styles.eyebrowText}>{t("home.brandEyebrow")}</Text>
            </View>
            <View style={styles.brandRow}>
              <Text style={styles.appName}>WOD Strategist</Text>
              <View style={styles.voltDot} />
            </View>
            <Text style={styles.subtitle}>{t("auth.signup")}</Text>
          </View>

          <View style={styles.formCard}>
            <Text style={styles.label}>{t("auth.username")}</Text>
            <TextInput
              style={styles.input}
              placeholder="username"
              placeholderTextColor={T.inkMuted}
              value={username}
              onChangeText={setUsername}
              autoCapitalize="none"
              autoCorrect={false}
              maxLength={20}
              returnKeyType="next"
            />

            <Text style={styles.label}>{t("auth.password")}</Text>
            <TextInput
              style={styles.input}
              placeholder="••••••••"
              placeholderTextColor={T.inkMuted}
              value={password}
              onChangeText={setPassword}
              secureTextEntry
              maxLength={128}
              returnKeyType="next"
            />

            <Text style={styles.label}>{t("auth.confirmPassword")}</Text>
            <TextInput
              style={styles.input}
              placeholder="••••••••"
              placeholderTextColor={T.inkMuted}
              value={confirmPassword}
              onChangeText={setConfirmPassword}
              secureTextEntry
              maxLength={128}
              returnKeyType="go"
              onSubmitEditing={handleSignup}
            />

            <TouchableOpacity
              style={[
                styles.primaryBtn,
                (loading ||
                  !username.trim() ||
                  !password ||
                  !confirmPassword) &&
                  styles.btnDisabled,
              ]}
              onPress={handleSignup}
              disabled={
                loading || !username.trim() || !password || !confirmPassword
              }
            >
              {loading ? (
                <ActivityIndicator color={T.voltInk} />
              ) : (
                <Text style={styles.primaryBtnText}>{t("auth.signup")}</Text>
              )}
            </TouchableOpacity>
          </View>

          <View style={styles.footer}>
            <Text style={styles.footerText}>{t("auth.haveAccount")}</Text>
            <TouchableOpacity
              onPress={() => router.replace("/auth/login" as any)}
            >
              <Text style={styles.footerLink}>{t("auth.login")}</Text>
            </TouchableOpacity>
          </View>
        </ScrollView>
      </KeyboardAvoidingView>
    </SafeAreaView>
  );
}
